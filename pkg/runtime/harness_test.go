// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/eritest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
)

// TestMain runs the tests in a user and network namespace of their own, so
// they can create the taps the machines' interfaces name.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == relayArg {
		// A relay unit (relayCommand): this binary is its ectobase-ch-relay.
		os.Exit(migration.Main(os.Args[2:]))
	}
	os.Exit(chtest.InUserNS(m))
}

// relayArg makes the test binary the relay.
const relayArg = "ectobase-ch-relay"

// relayCommand is MigrationConfig.Relay for the tests: this binary, in
// the tests' network namespace.
func relayCommand(t *testing.T) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv, err := chtest.InOurNetwork([]string{exe, relayArg})
	if err != nil {
		t.Fatal(err)
	}
	return argv
}

func unique(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

var lastOrder atomic.Uint64

// order is the number of the next AttachVolume or DetachVolume (AttachVolumeRequest.order).
func order() uint64 { return lastOrder.Add(1) }

// host is one provider: a Server on its own state directory, unit prefix
// and, with a CA, relay listener.
type host struct {
	env    chtest.Env
	cfg    Config
	srv    *Server
	client machinev1alpha1.MachineRuntimeClient
	conn   grpc.ClientConnInterface
	grpc   *grpc.Server
	held   sync.Map
}

// testMinUptime is the test hosts' MigrationConfig.MinUptime, the mitigation
// of the device_tree deadlock (cloud-hypervisor#9463): past the firmware's
// PCI setup, 0.22-0.28 s after the boot,
// and shorter than the daemon's default. A test waits it out before it
// migrates (awaitMinUptime); one that does not is refused, and never hangs.
const testMinUptime = 2 * time.Second

// awaitMinUptime waits, for as long as ctx allows, until the guest of
// machine id has run MinUptime: Migrate then starts at the first call.
func (h *host) awaitMinUptime(ctx context.Context, id string) error {
	for {
		err := h.srv.checkUptime(id)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// newHost starts a provider. ca enables live migration.
func newHost(t *testing.T, ca *certtest.CA) *host {
	t.Helper()
	return newHostWith(t, ca, nil)
}

// newHostWith starts a provider whose Config mod changes first, if not nil.
func newHostWith(t *testing.T, ca *certtest.CA, mod func(*Config)) *host {
	t.Helper()
	env := chtest.Require(t)
	chtest.RequireSystemd(t)
	// Hosts on one manager are distinct: a prefix and a slice of their own
	// (Decision 39), so none lists, stops or kills another's units.
	prefix := unique("ectobase-test") + "-"
	slice := chtest.UserSlice(t)
	l, err := launcher.NewSystemd(t.Context(), launcher.SystemdOptions{User: true, Prefix: prefix, Slice: slice, StopTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Whatever the test left running.
		ctx := context.Background()
		units, err := l.List(ctx)
		if err != nil {
			t.Logf("cleanup: listing the units: %v", err)
		}
		for _, id := range launcher.IDs(units) {
			if err := l.Kill(ctx, id); err != nil {
				t.Logf("cleanup: killing %s: %v", id, err)
			}
		}
		l.Close()
	})
	h := &host{env: env, cfg: Config{
		StateDir:            chtest.ShortDir(t, "ch-"),
		CloudHypervisor:     env.CloudHypervisor,
		Firmware:            env.Firmware,
		Launcher:            l,
		GracefulStopTimeout: 3 * time.Second,
		// The tests' block_paths are files in /tmp.
		WritablePaths: []string{"/tmp"},
	}}
	if ca != nil {
		name := unique("host")
		hc := ca.Host(t, name)
		ln, err := migration.Listen("127.0.0.1:0", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		h.cfg.Migration = &MigrationConfig{
			Listener: ln, Advertise: ln.Addr().String(),
			Files: migration.Files{CA: hc.CA, Cert: hc.Cert, Key: hc.Key}, Relay: relayCommand(t),
			MinUptime: testMinUptime,
		}
	}
	if mod != nil {
		mod(&h.cfg)
	}
	t.Cleanup(func() { noKeyIn(t, h.cfg.StateDir) })
	h.start(t)
	return h
}

// noKeyIn fails t if a file below dir holds a private key: whatever became of a migration,
// the relay's configuration is not left. Disks are larger than what it reads.
func noKeyIn(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		if fi, err := e.Info(); err != nil || fi.Size() > 1<<20 {
			return err
		}
		data, err := os.ReadFile(path)
		if bytes.Contains(data, []byte("PRIVATE KEY")) {
			t.Errorf("a private key is left in %s", path)
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // the VMs may still run
		t.Errorf("looking for private keys: %v", err)
	}
}

type heldCreate struct {
	id               string
	arrived, release chan struct{}
}

func (h *host) hold(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	if c, ok := req.(*machinev1alpha1.CreateMachineRequest); ok {
		if held, ok := h.held.LoadAndDelete(c.GetRef().GetId()); ok {
			close(held.(*heldCreate).arrived)
			<-held.(*heldCreate).release
			ctx = context.WithoutCancel(ctx)
		}
	}
	return next(ctx, req)
}

// start (re)starts the server on the host's state directory.
func (h *host) start(t *testing.T) {
	t.Helper()
	srv, err := New(t.Context(), h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The relay enters the tests' network namespace (relayCommand), which a
	// sandboxed unit of the user manager, in a user namespace of its own,
	// cannot. The VMMs are sandboxed; make test-vm sandboxes both as root.
	srv.relayUnsandboxed = true
	h.srv = srv
	var once sync.Once
	t.Cleanup(func() { once.Do(srv.Close) })
	h.grpc = grpc.NewServer(grpc.UnaryInterceptor(h.hold))
	srv.Register(h.grpc)
	h.conn = eritest.ServeOn(t, h.grpc)
	h.client = machinev1alpha1.NewMachineRuntimeClient(h.conn)
}

// restart stops the server, keeping the VMs, and starts a new one.
func (h *host) restart(t *testing.T) {
	t.Helper()
	h.grpc.Stop()
	h.srv.Close()
	h.start(t)
}

// spec is a machine of 1 vCPU and 256 MiB.
func spec(ignition string, vols ...*machinev1alpha1.Volume) *machinev1alpha1.MachineSpec {
	return &machinev1alpha1.MachineSpec{
		Resources: &machinev1alpha1.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20},
		Power:     machinev1alpha1.Power_POWER_ON,
		Ignition:  []byte(ignition),
		Volumes:   vols,
	}
}

// blockVolume is a volume on a block_path: a file.
func blockVolume(name, path string) *machinev1alpha1.Volume {
	return &machinev1alpha1.Volume{Name: name, Bus: "virtio", Device: &corev1alpha1.VolumeDevice{
		Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: path}}}
}

// fileDisk is a volume on a new, sparse file of size bytes.
func fileDisk(t *testing.T, name string, size int64) *machinev1alpha1.Volume {
	t.Helper()
	path := filepath.Join(chtest.ShortDir(t, "disk-"), name+".raw")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	return blockVolume(name, path)
}

// tapInterface is an interface on a new tap.
func tapInterface(name string) *machinev1alpha1.Interface {
	return &machinev1alpha1.Interface{Name: name, Model: "virtio", Mac: "52:54:00:12:34:56",
		Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_Tap{Tap: &corev1alpha1.TapDevice{Name: unique("tap")[:12]}}}}
}

func ref(id, mid string, epoch int64) *machinev1alpha1.MachineRef {
	return &machinev1alpha1.MachineRef{Id: id, MachineId: mid, Epoch: epoch}
}

// create creates a machine and deletes it when the test ends.
func (h *host) create(t *testing.T, r *machinev1alpha1.MachineRef, mode corev1alpha1.GrantMode, s *machinev1alpha1.MachineSpec) *machinev1alpha1.Machine {
	t.Helper()
	t.Cleanup(func() {
		// After a restart the client may be closed already: the host's cleanup
		// kills what is left.
		_, _ = h.client.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: r})
	})
	resp, err := h.client.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: mode, Spec: s})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetMachine()
}

// wait polls GetMachine until cond holds.
func (h *host) wait(t *testing.T, id, what string, cond func(*machinev1alpha1.Machine) bool) *machinev1alpha1.Machine {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := h.client.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: id})
		if err == nil && cond(resp.GetMachine()) {
			return resp.GetMachine()
		}
		if time.Now().After(deadline) {
			t.Fatalf("machine %s: waited for %s; last %v, %v", id, what, resp.GetMachine(), err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func isState(st machinev1alpha1.MachineState) func(*machinev1alpha1.Machine) bool {
	return func(m *machinev1alpha1.Machine) bool { return m.GetState() == st }
}

// guest is a console on a machine's guest: a Console session (session) or
// a direct connection to the serial socket (chtest.Serial).
type guest interface {
	Send(t testing.TB, line string)
	Output() string
	WaitFor(t testing.TB, want string, timeout time.Duration) string
}

// serial connects to the serial socket of machine id directly, as a
// client of the VMM, not of the server.
func (h *host) serial(t *testing.T, id string) *chtest.Serial {
	t.Helper()
	return chtest.DialSerial(t, filepath.Join(h.cfg.StateDir, "vm", id, serialSocket))
}

// session is a Console session.
type session struct {
	stream machinev1alpha1.MachineRuntime_ConsoleClient
	mu     sync.Mutex
	out    strings.Builder
}

// console opens a session on the machine's console, and returns once it is open.
func (h *host) console(t *testing.T, r *machinev1alpha1.MachineRef) *session {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, err := h.client.Console(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Start{Start: &machinev1alpha1.ConsoleStart{Ref: r}}}); err != nil {
		t.Fatal(err)
	}
	if md, err := stream.Header(); err != nil || md == nil {
		_, err = stream.Recv()
		t.Fatalf("Console: %v", err)
	}
	c := &session{stream: stream}
	go func() {
		for {
			resp, err := stream.Recv()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.out.Write(resp.GetStdout())
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *session) Output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *session) Send(t testing.TB, line string) {
	t.Helper()
	if err := c.stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Stdin{Stdin: []byte(line + "\n")}}); err != nil {
		t.Fatal(err)
	}
}

func (c *session) WaitFor(t testing.TB, want string, timeout time.Duration) string {
	t.Helper()
	return chtest.WaitOutput(t, c.Output, want, timeout)
}

// guestRun runs cmd in the guest once and returns what the guest printed
// from then on, up to the end of cmd. A unique marker ends each run, so an
// earlier run's marker never matches.
func guestRun(t *testing.T, g guest, cmd string) string {
	t.Helper()
	tag := strings.ToUpper(strings.ReplaceAll(unique("done"), "-", ""))
	before := len(g.Output())
	// The shell expands $((1)), so the echoed command line never holds the
	// marker the output does.
	g.Send(t, fmt.Sprintf("%s; echo %s-$((1))", cmd, tag))
	out := g.WaitFor(t, tag+"-1\r", 30*time.Second)
	return out[min(before, len(out)):]
}

// guestHas runs cmd in the guest until its output contains want, for up to
// 30 s.
func guestHas(t *testing.T, g guest, cmd, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		out := guestRun(t, g, cmd)
		if strings.Contains(out, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the guest's %q never showed %q:\n%s", cmd, want, out)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// guestLacks checks, once, that cmd's output in the guest does not contain
// unwanted.
func guestLacks(t *testing.T, g guest, cmd, unwanted string) {
	t.Helper()
	if out := guestRun(t, g, cmd); strings.Contains(out, unwanted) {
		t.Fatalf("the guest's %q shows %q:\n%s", cmd, unwanted, out)
	}
}
