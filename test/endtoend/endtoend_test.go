// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Package endtoend moves a machine whose boot disk is a ceph-rbd volume of
// provider-ceph, staged by its krbd VolumePlugin as a block device, between
// two hosts as core would: live, a live migration cancelled before the
// hand-off, and offline. It runs in the NixOS VM test
// (nix/vmtest/e2e.py) on hostA, which reaches hostB's providers through
// forwarded sockets (ECTOBASE_E2E_HOST_B_*).
package endtoend

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	volumepluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/volumeplugin/v1alpha1"
	volumeruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/volumeruntime/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ceph/pkg/rbdruntime"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/eritest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/runtime"
)

const (
	active = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE
	target = corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET
	// flushed: every write that the holder was told of is in the volume.
	flushed = corev1alpha1.ReleaseOutcome_RELEASE_OUTCOME_FLUSHED
	// cellUID is the UID of the ComputeCell both hosts are in.
	cellUID = "cell-uid"
	// bindingRevision is the revision of every attachment's one host binding.
	bindingRevision = 1
	// stateDir is hostA's MachineRuntime's --state-dir (the default; e2e.py).
	stateDir = "/var/lib/ectobase-ch"
)

func unique(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

// host is one host's providers: provider-ceph's VolumePlugin and this
// MachineRuntime, both daemons, reached over their ERI sockets, and the
// probe that lists the machines whose guest runs there. addr is its address
// on the storage network, generation the name it works under, of its present boot.
type host struct {
	name       string
	addr       string
	generation string
	vn         volumepluginv1alpha1.VolumePluginClient
	mr         machinev1alpha1.MachineRuntimeClient
	id         identityv1alpha1.IdentityClient
	probe      string
}

// incarnation is the host as a binding names it. It does not reboot in the
// test: its UID and its generation stay.
func (h *host) incarnation() *corev1alpha1.HostIncarnation {
	return &corev1alpha1.HostIncarnation{Name: h.name, Uid: h.name + "-uid", Generation: h.generation}
}

// dialHost connects to the sockets the VM test names in
// ECTOBASE_E2E_<NAME>_MACHINE and _VOLUME; _PROBE is the host:port of its
// guest probe, _ADDRESS its storage-network IP, _BOOT_ID the id of its boot.
func dialHost(t *testing.T, name string) *host {
	t.Helper()
	env := "ECTOBASE_E2E_" + strings.ToUpper(name)
	machine, volume, probe, addr := os.Getenv(env+"_MACHINE"), os.Getenv(env+"_VOLUME"), os.Getenv(env+"_PROBE"), os.Getenv(env+"_ADDRESS")
	boot := os.Getenv(env + "_BOOT_ID")
	if machine == "" || volume == "" || probe == "" || addr == "" || boot == "" {
		t.Skipf("%s_MACHINE, _VOLUME, _PROBE, _ADDRESS and _BOOT_ID are not set: run in the NixOS VM test (make test-vm)", env)
	}
	mc, err := socket.Dial("unix://" + machine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	vc, err := socket.Dial("unix://" + volume)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vc.Close() })
	return &host{
		name: name, addr: addr, generation: subject.NewGeneration(boot), vn: volumepluginv1alpha1.NewVolumePluginClient(vc),
		mr: machinev1alpha1.NewMachineRuntimeClient(mc), id: identityv1alpha1.NewIdentityClient(mc),
		probe: probe,
	}
}

// guests lists the machines whose guest runs on h, from its probe
// (nix/vmtest/e2e.py, ectobase-guests): those whose VMM unit runs and
// whose event monitor's last word on the vCPUs is booted or resumed.
func (h *host) guests() ([]string, error) {
	conn, err := net.DialTimeout("tcp", h.probe, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var ids []string
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		if line := sc.Text(); line == "end" {
			return ids, nil
		} else if line != "" {
			ids = append(ids, line)
		}
	}
	return nil, fmt.Errorf("%s's probe ended early: %v", h.name, sc.Err())
}

// sampler counts the guests that run on all hosts, every 100 ms, until
// the test ends.
type sampler struct {
	mu                 sync.Mutex
	samples, errs, two int
	byCount            map[int]int
	firstErr, firstTwo string
}

// neverTwo fails the test if the guest ever ran on two hosts at once, in
// two samples in a row (the event monitor writes a moment late), or if
// more than 5% of the samples could not be taken.
func neverTwo(t *testing.T, hosts ...*host) *sampler {
	t.Helper()
	s := &sampler{byCount: map[int]int{}}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		run := 0
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
			var all []string
			var err error
			for _, h := range hosts {
				ids, e := h.guests()
				if e != nil {
					err = e
					break
				}
				for _, id := range ids {
					all = append(all, h.name+":"+id)
				}
			}
			s.mu.Lock()
			s.samples++
			switch {
			case err != nil:
				s.errs++
				if s.firstErr == "" {
					s.firstErr = err.Error()
				}
				run = 0
			case len(all) >= 2:
				s.byCount[len(all)]++
				if run++; run >= 2 {
					s.two++
					if s.firstTwo == "" {
						s.firstTwo = strings.Join(all, " ")
					}
				}
			default:
				s.byCount[len(all)]++
				run = 0
			}
			s.mu.Unlock()
		}
	})
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
		s.mu.Lock()
		defer s.mu.Unlock()
		t.Logf("guest sampler: %d samples; by running guests %v; %d errors", s.samples, s.byCount, s.errs)
		if s.two > 0 {
			t.Errorf("the guest ran on two hosts at once (%d samples), first: %s", s.two, s.firstTwo)
		}
		if s.errs*20 > s.samples {
			t.Errorf("%d of %d samples failed, first: %s", s.errs, s.samples, s.firstErr)
		}
	})
	return s
}

// running checks that the guest runs on h, as machine id, and nowhere
// else.
func running(t *testing.T, on *host, id string, hosts ...*host) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var all []string
		for _, h := range hosts {
			ids, err := h.guests()
			if err != nil {
				t.Fatal(err)
			}
			for _, g := range ids {
				all = append(all, h.name+":"+g)
			}
		}
		if len(all) == 1 && all[0] == on.name+":"+id {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("guests running: %v, want only %s:%s", all, on.name, id)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// console collects a Console session's output.
type console struct {
	stream machinev1alpha1.MachineRuntime_ConsoleClient
	mu     sync.Mutex
	out    strings.Builder
}

func (h *host) console(t *testing.T, ref *machinev1alpha1.MachineRef) *console {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, err := h.mr.Console(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Start{Start: &machinev1alpha1.ConsoleStart{Ref: ref}}}); err != nil {
		t.Fatal(err)
	}
	c := &console{stream: stream}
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

func (c *console) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *console) send(t *testing.T, line string) {
	t.Helper()
	if err := c.stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Stdin{Stdin: []byte(line + "\n")}}); err != nil {
		t.Fatal(err)
	}
}

// waitFor waits for re in the output after offset from, and returns its
// submatches and the offset past it.
func (c *console) waitFor(t *testing.T, re *regexp.Regexp, from int) ([]string, int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		out := c.output()
		if loc := re.FindStringSubmatchIndex(out[from:]); loc != nil {
			m := re.FindStringSubmatch(out[from:])
			return m, from + loc[1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("waited for %s on the console; got:\n%s", re, out[from:])
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// advances waits until the guest's counter is past n, and returns it: the
// guest writes on.
func (c *console) advances(t *testing.T, n int) int {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		if got := c.counter(t); got > n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the guest's counter stays at or below %d", n)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// counter asks the guest for the counter's next block, through the
// console. The counter must have started (started).
func (c *console) counter(t *testing.T) int {
	t.Helper()
	n, ok := c.readCounter(t)
	if !ok {
		t.Fatal("the guest reads no counter from its disk")
	}
	return n
}

// started waits until the guest's counter wrote its first block: the guest
// prints ECTOBASE-COUNTER-VERIFIED before that.
func (c *console) started(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		if _, ok := c.readCounter(t); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the guest's counter wrote nothing")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// readCounter is one read of the counter's next block by the guest; false
// when the block holds none.
func (c *console) readCounter(t *testing.T) (int, bool) {
	t.Helper()
	tag := unique("CTR")
	from := len(c.output())
	c.send(t, "echo "+tag+" $(dd if=/dev/vda bs=512 skip=131072 count=1 iflag=direct 2>/dev/null | head -c 20)")
	// The answer ends its line; the echoed command goes on after the tag.
	m, _ := c.waitFor(t, regexp.MustCompile(tag+`(?: next(\d+))?[ \r]*\n`), from)
	if m[1] == "" {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n, true
}

func (h *host) wait(t *testing.T, id string, what string, cond func(*machinev1alpha1.Machine) bool) *machinev1alpha1.Machine {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		resp, err := h.mr.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: id})
		if err == nil && cond(resp.GetMachine()) {
			return resp.GetMachine()
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: machine %s: waited for %s; last %v, %v", h.name, id, what, resp.GetMachine(), err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func isState(st machinev1alpha1.MachineState) func(*machinev1alpha1.Machine) bool {
	return func(m *machinev1alpha1.Machine) bool { return m.GetState() == st }
}

func terminal(m *machinev1alpha1.Machine) bool {
	switch m.GetMigration().GetPhase() {
	case machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED, machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED, machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED:
		return true
	}
	return false
}

// TestMigrateACephBackedMachine: a machine on hostA whose boot disk is a
// ceph-rbd volume staged by provider-ceph's krbd VolumePlugin counts on that
// disk. It live-migrates to hostB: the source lets go of the volume while the
// guest is paused, and only then the target may write. A live migration back
// is cancelled before the hand-off and the machine runs on, on hostB; then
// it moves offline to hostA (stop, release, a new epoch). Both hosts are alive
// throughout: every epoch ends with its host's statement, and nothing is
// fenced. At each step the guest's counter goes on from where it was, and at
// the end the guest verifies every block it wrote. The guest never runs on both
// hosts at once.
func TestMigrateACephBackedMachine(t *testing.T) {
	c := vmCluster(t)
	a, b := dialHost(t, "host_a"), dialHost(t, "host_b")
	ctx := t.Context()

	// Both hosts' freezer checks passed: they advertise live migration.
	for _, h := range []*host{a, b} {
		info, err := h.id.GetInfo(ctx, &identityv1alpha1.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		caps := info.GetCapabilities()
		if caps[runtime.CapabilityLiveMigration] != "true" || caps[runtime.CapabilityMigrationGroup] == "" {
			t.Fatalf("%s's capabilities %v: want live migration and a migration group (the cgroup freezer check)", h.name, caps)
		}
		t.Logf("%s: live-migration %s, migration-group %s", h.name, caps[runtime.CapabilityLiveMigration], caps[runtime.CapabilityMigrationGroup])
	}

	rt, err := rbdruntime.New(rbdruntime.Config{ConfPath: c.conf, KeyringPath: c.keyring, Pool: pool, StateDir: t.TempDir(), Log: slog.New(slog.DiscardHandler),
		CellCA: cellCA(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	vr := volumeruntimev1alpha1.NewVolumeRuntimeClient(eritest.Serve(t, rt.Register))

	vol := unique("vol")
	if _, err := vr.CreateVolume(ctx, &volumeruntimev1alpha1.CreateVolumeRequest{VolumeId: vol, SizeBytes: 256 << 20}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = vr.DeleteVolume(context.Background(), &volumeruntimev1alpha1.DeleteVolumeRequest{VolumeId: vol})
	})
	guest, err := os.ReadFile(os.Getenv("ECTOBASE_CH_TEST_GUEST") + "/disk.raw")
	if err != nil {
		t.Fatal(err)
	}
	c.writeImage(t, vol, guest)

	// Central gives the volume to the cell of both hosts, which has the epochs after
	// the first. The cell takes and gives back every attachment below.
	delegation := &corev1alpha1.Delegation{AssignmentUid: unique("assignment"), CellUid: cellUID, BaseAttachmentId: unique("att"), BaseEpoch: 1, UpToEpoch: 1000}
	cell := &corev1alpha1.DelegationRef{AssignmentUid: delegation.GetAssignmentUid(), CellUid: cellUID}
	if _, err := vr.Delegate(ctx, &volumeruntimev1alpha1.DelegateRequest{VolumeId: vol, Delegation: delegation}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = vr.Unpublish(context.Background(), &volumeruntimev1alpha1.UnpublishRequest{AttachmentId: delegation.GetBaseAttachmentId(), VolumeId: vol, Epoch: delegation.GetBaseEpoch(),
			EndsDelegation: &corev1alpha1.EndedDelegation{AssignmentUid: delegation.GetAssignmentUid(), UpToEpoch: delegation.GetUpToEpoch()}})
	})

	// stage publishes the volume to a new attachment, authorizes h for it
	// (its first and only binding) and stages it there with the credential
	// that answers, as core's volumeprovider and computelet do; it returns
	// the machine's boot volume, the attachment and its release: Unstage, then
	// Unpublish with the statement that h's plugin signed. The release answers
	// the outcome that the backend took from it.
	stage := func(h *host, epoch int64, mode corev1alpha1.GrantMode) (*machinev1alpha1.Volume, string, func() corev1alpha1.ReleaseOutcome) {
		t.Helper()
		att := fmt.Sprintf("%s.%d", delegation.GetBaseAttachmentId(), epoch)
		pub, err := vr.Publish(ctx, &volumeruntimev1alpha1.PublishRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch, Mode: mode, Delegation: cell})
		if err != nil {
			t.Fatalf("Publish at epoch %d: %v", epoch, err)
		}
		if len(pub.GetConnection().GetCredential()) != 0 {
			t.Fatalf("Publish at epoch %d answered a credential before a host was authorized", epoch)
		}
		auth, err := vr.AuthorizeHost(ctx, &volumeruntimev1alpha1.AuthorizeHostRequest{
			AttachmentId: att, VolumeId: vol, Epoch: epoch, Mode: mode,
			Host: h.incarnation(), Addresses: []string{h.addr}, CellUid: cellUID,
			InstanceUid: unique("instance"), MachineEpoch: epoch, BindingRevision: bindingRevision, Delegation: cell,
		})
		if err != nil {
			t.Fatalf("AuthorizeHost of %s at epoch %d: %v", h.name, epoch, err)
		}
		conn := pub.GetConnection()
		conn.Credential = auth.GetCredential()
		st, err := h.vn.Stage(ctx, &volumepluginv1alpha1.StageRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch, Mode: mode, Connection: conn, Host: h.incarnation()})
		if err != nil {
			t.Fatalf("Stage on %s: %v", h.name, err)
		}
		if st.GetDevice().GetBlockPath() == "" {
			t.Fatalf("Stage on %s returned %v, want a block_path", h.name, st.GetDevice())
		}
		t.Logf("epoch %d staged on %s as %s", epoch, h.name, st.GetDevice().GetBlockPath())
		released := false
		letGo := func() (corev1alpha1.ReleaseOutcome, error) {
			var un *volumepluginv1alpha1.UnstageResponse
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
				var err error
				un, err = h.vn.Unstage(context.Background(), &volumepluginv1alpha1.UnstageRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch,
					Host: h.incarnation(), BindingRevision: bindingRevision})
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					return 0, fmt.Errorf("Unstage: %w", err)
				}
			}
			resp, err := vr.Unpublish(context.Background(), &volumeruntimev1alpha1.UnpublishRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch,
				Statements: []*corev1alpha1.SignedStatement{un.GetStatement()}, Delegation: cell})
			if err != nil {
				return 0, fmt.Errorf("Unpublish: %w", err)
			}
			if resp.GetFenced() {
				return 0, errors.New("Unpublish: the attachment was fenced")
			}
			released = true
			return resp.GetOutcome(), nil
		}
		t.Cleanup(func() {
			if !released {
				_, _ = letGo()
			}
		})
		release := func() corev1alpha1.ReleaseOutcome {
			t.Helper()
			outcome, err := letGo()
			if err != nil {
				t.Fatalf("the release of %s at epoch %d on %s: %v", att, epoch, h.name, err)
			}
			return outcome
		}
		return &machinev1alpha1.Volume{Name: "root", Bus: "virtio", Device: st.GetDevice()}, att, release
	}
	spec := func(root *machinev1alpha1.Volume) *machinev1alpha1.MachineSpec {
		return &machinev1alpha1.MachineSpec{
			Resources: &machinev1alpha1.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20},
			Power:     machinev1alpha1.Power_POWER_ON,
			Ignition:  []byte("#cloud-config\n# ectobase-counter\n"),
			Volumes:   []*machinev1alpha1.Volume{root},
		}
	}
	create := func(h *host, ref *machinev1alpha1.MachineRef, mode corev1alpha1.GrantMode, s *machinev1alpha1.MachineSpec) {
		t.Helper()
		t.Cleanup(func() {
			_, _ = h.mr.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: ref})
		})
		if _, err := h.mr.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: ref, Mode: mode, Spec: s}); err != nil {
			t.Fatalf("CreateMachine on %s: %v", h.name, err)
		}
	}
	mid := unique("machine")
	ref := func(epoch int64) *machinev1alpha1.MachineRef {
		return &machinev1alpha1.MachineRef{Id: unique("m"), MachineId: mid, Epoch: epoch}
	}

	// Epoch 2 on hostA; the guest counts.
	m1 := ref(2)
	root1, att1, release1 := stage(a, 2, active)
	// hostA's device. Later hostB's is listed too if the hosts share a kernel.
	source := mappingsOf(t, vol)
	if len(source) != 1 {
		t.Fatalf("mappings of the volume, staged on hostA: %v, want one", source)
	}
	create(a, m1, active, spec(root1))
	a.wait(t, m1.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	conA := a.console(t, m1)
	conA.waitFor(t, regexp.MustCompile(`ECTOBASE-COUNTER-VERIFIED 0\r?\n`), 0)
	conA.started(t)
	// The probes see the guest, on hostA only; from now on it never runs
	// on both hosts.
	running(t, a, m1.Id, a, b)
	neverTwo(t, a, b)
	// The counter writes on before the move.
	conA.advances(t, conA.counter(t)+10)

	// Live to hostB at epoch 3: the target is staged read-only and receives
	// paused. Then the source goes: its machine is deleted and its host lets go
	// of the volume. Only after that does the storage go over
	// (VolumeRuntime.Promote, then VolumePlugin.Promote), and last the guest
	// (MachineRuntime.Promote), as core orders them.
	m2 := ref(3)
	root2, att2, release2 := stage(b, 3, target)
	create(b, m2, target, spec(root2))
	b.wait(t, m2.Id, "AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	prep, err := b.mr.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: m2, AttemptId: "e2e-attempt-1"})
	if err != nil {
		t.Fatal(err)
	}
	before := conA.counter(t)
	start := time.Now()
	endpoint1 := prep.GetEndpoint()
	if _, err := a.mr.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: m1, TargetEndpoint: prep.GetEndpoint(), AttemptId: "e2e-attempt-1"}); err != nil {
		t.Fatal(err)
	}
	if m := a.wait(t, m1.Id, "a terminal phase", terminal); m.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("the live migration to hostB: %v", m.GetMigration())
	}
	succeeded := time.Now()
	t.Logf("live migration hostA -> hostB: SUCCEEDED after %v", succeeded.Sub(start).Round(time.Millisecond))
	// hostB holds the guest paused until its Promote: the guest's
	// counter, as the cluster holds it, stands still.
	b.wait(t, m2.Id, "PAUSED", isState(machinev1alpha1.MachineState_MACHINE_STATE_PAUSED))
	frozen := c.counter(t, vol)
	if frozen < before {
		t.Fatalf("the counter on the volume: %d, below the %d the guest wrote before the move", frozen, before)
	}

	// After the hand-off a cancel changes nothing: core rolls forward.
	if c, err := a.mr.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: m1, AttemptId: "e2e-attempt-1", TargetEndpoint: endpoint1}); err != nil || c.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("CancelMigration after the hand-off: %v, %v", c, err)
	}

	// The storage does not go over while the source holds it.
	promoteVolume := func() (*volumeruntimev1alpha1.PromoteResponse, error) {
		return vr.Promote(ctx, &volumeruntimev1alpha1.PromoteRequest{AttachmentId: att2, VolumeId: vol, Epoch: 3,
			Host: b.incarnation(), BindingRevision: bindingRevision, Delegation: cell})
	}
	if _, err := promoteVolume(); eristatus.Reason(err) != eristatus.ReasonReleaseRequired {
		t.Fatalf("VolumeRuntime.Promote beside the source: %v, want RELEASE_REQUIRED", err)
	}

	// The source goes: its VMM closes the device, and hostA lets go of it.
	t0 := time.Now()
	if _, err := a.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: m1}); err != nil {
		t.Fatal(err)
	}
	sourceDelete := time.Since(t0)
	t0 = time.Now()
	if got := release1(); got != flushed {
		t.Fatalf("the source's release: %v, want FLUSHED", got)
	}
	sourceRelease := time.Since(t0)
	if mapped := mappingsOf(t, vol); slices.Contains(mapped, source[0]) {
		t.Fatalf("hostA still maps the volume after the source's Unstage: %v", mapped)
	}

	// The storage handoff, before the runtime Promote.
	t0 = time.Now()
	promoted, err := promoteVolume()
	if err != nil {
		t.Fatal(err)
	}
	runtimePromote := time.Since(t0)
	if w := promoted.GetPreviousWriter(); w.GetAttachmentId() != att1 || w.GetEpoch() != 2 || w.GetFenced() || w.GetOutcome() != flushed {
		t.Fatalf("the writer before the target: %v, want %s at epoch 2, not fenced, FLUSHED", w, att1)
	}
	t0 = time.Now()
	if _, err := b.vn.Promote(ctx, &volumepluginv1alpha1.PromoteRequest{AttachmentId: att2, VolumeId: vol, Epoch: 3, Host: b.incarnation()}); err != nil {
		t.Fatal(err)
	}
	pluginPromote := time.Since(t0)
	// Handed over, and still paused: nothing executed, nothing written.
	time.Sleep(3 * time.Second)
	if m := b.wait(t, m2.Id, "PAUSED", func(*machinev1alpha1.Machine) bool { return true }); m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_PAUSED {
		t.Fatalf("the target after the storage handoff, before its Promote: %v, want PAUSED", m.GetState())
	}
	if n := c.counter(t, vol); n != frozen {
		t.Fatalf("the counter moved from %d to %d while the target was paused", frozen, n)
	}
	t0 = time.Now()
	if _, err := b.mr.Promote(ctx, &machinev1alpha1.PromoteRequest{Ref: m2, AttemptId: "e2e-attempt-1"}); err != nil {
		t.Fatal(err)
	}
	machinePromote := time.Since(t0)
	b.wait(t, m2.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	resumed := time.Now()
	running(t, b, m2.Id, a, b)
	conB := b.console(t, m2)
	after := conB.counter(t)
	if after < frozen {
		t.Fatalf("the counter on hostB: %d frozen on the volume, %d after the resume", frozen, after)
	}
	later := conB.advances(t, after)
	t.Logf("counter: %d on hostA before the move, %d on the volume while paused, %d on hostB after the resume, then %d", before, frozen, after, later)
	t.Logf("handoff: DeleteMachine of the source %v, its Unstage and Unpublish %v, VolumeRuntime.Promote %v, VolumePlugin.Promote %v, MachineRuntime.Promote %v; paused %v from SUCCEEDED to RUNNING (with a 3 s hold)",
		sourceDelete.Round(time.Millisecond), sourceRelease.Round(time.Millisecond), runtimePromote.Round(time.Millisecond), pluginPromote.Round(time.Millisecond),
		machinePromote.Round(time.Millisecond), resumed.Sub(succeeded).Round(time.Millisecond))
	notFenced(t, rt, vol)

	// Live back to hostA at epoch 4, cancelled before the hand-off: the
	// migration stream is slowed by policing hostA's ingress to 40 Mbit/s.
	if out, err := exec.Command("sh", "-c", "tc qdisc add dev eth1 handle ffff: ingress && tc filter add dev eth1 parent ffff: protocol ip u32 match u32 0 0 police rate 40mbit burst 256k drop").CombinedOutput(); err != nil {
		t.Fatalf("slowing hostA's ingress: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tc", "qdisc", "del", "dev", "eth1", "ingress").Run() })
	m3 := ref(4)
	root3, _, release3 := stage(a, 4, target)
	create(a, m3, target, spec(root3))
	a.wait(t, m3.Id, "AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	prep, err = a.mr.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: m3, AttemptId: "e2e-attempt-2"})
	if err != nil {
		t.Fatal(err)
	}
	endpoint2 := prep.GetEndpoint()
	if _, err := b.mr.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: m2, TargetEndpoint: prep.GetEndpoint(), AttemptId: "e2e-attempt-2"}); err != nil {
		t.Fatal(err)
	}
	// The stream is under way: it reached the target relay on hostA, where
	// this test runs, and the migration still runs.
	claimed := filepath.Join(stateDir, "vm", m3.Id, migration.ClaimedFile)
	for deadline := time.Now().Add(time.Minute); ; {
		if _, err := os.Stat(claimed); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the migration back never reached hostA's relay (%s)", claimed)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if m := b.wait(t, m2.Id, "the migration", func(*machinev1alpha1.Machine) bool { return true }); m.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING {
		t.Fatalf("the migration back, under way: %v, want RUNNING", m.GetMigration())
	}
	if _, err := b.mr.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: m2, AttemptId: "e2e-attempt-2", TargetEndpoint: endpoint2}); err != nil {
		t.Fatal(err)
	}
	if m := b.wait(t, m2.Id, "a terminal phase", terminal); m.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED {
		t.Fatalf("the cancelled migration: %v", m.GetMigration())
	}
	t.Logf("the migration back to hostA: CANCELLED")
	_ = exec.Command("tc", "qdisc", "del", "dev", "eth1", "ingress").Run()
	// The rollback: the target goes; the source runs on.
	if _, err := a.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: m3}); err != nil {
		t.Fatal(err)
	}
	t.Logf("the cancelled target let go: %v", release3())
	b.wait(t, m2.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	running(t, b, m2.Id, a, b)
	n1 := conB.counter(t)
	n2 := conB.advances(t, n1)
	t.Logf("counter on hostB after the rollback: %d, then %d", n1, n2)

	// Offline to hostA at epoch 5: stop, release, a new epoch.
	from := len(conB.output())
	if _, err := b.mr.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: m2, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	b.wait(t, m2.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	m, _ := conB.waitFor(t, regexp.MustCompile(`ECTOBASE-COUNTER-STOPPED (\d+)\r?\n`), from)
	stopped := m[1]
	if _, err := b.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: m2}); err != nil {
		t.Fatal(err)
	}
	if got := release2(); got != flushed {
		t.Fatalf("the release of the stopped machine's volume: %v, want FLUSHED", got)
	}
	m4 := ref(5)
	root4, _, _ := stage(a, 5, active)
	create(a, m4, active, spec(root4))
	a.wait(t, m4.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	conA4 := a.console(t, m4)
	got, _ := conA4.waitFor(t, regexp.MustCompile(`ECTOBASE-COUNTER-(VERIFIED|BAD) (\d+)\r?\n`), 0)
	if got[1] != "VERIFIED" || got[2] != stopped {
		t.Fatalf("on hostA the counter is %s %s, want VERIFIED %s", got[1], got[2], stopped)
	}
	t.Logf("offline to hostA: STOPPED %s on hostB, VERIFIED %s on hostA", stopped, got[2])
	running(t, a, m4.Id, a, b)
	notFenced(t, rt, vol)
}

// cellCA is the CA of the hosts' cell, which issued their volume plugins the
// certificates they sign with (nix/vmtest/e2e.py): provider-ceph's
// Config.CellCA.
func cellCA(t *testing.T) func(string) (*x509.CertPool, error) {
	t.Helper()
	pem, err := os.ReadFile(os.Getenv("ECTOBASE_E2E_CELL_CA"))
	if err != nil {
		t.Fatalf("the cell's CA, ECTOBASE_E2E_CELL_CA: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("ECTOBASE_E2E_CELL_CA names a file without a certificate")
	}
	return func(uid string) (*x509.CertPool, error) {
		if uid != cellUID {
			return nil, fmt.Errorf("no CA is known for cell %q", uid)
		}
		return roots, nil
	}
}

// notFenced fails the test if the backend keeps a client off volume vol: no
// epoch of it ended by a Fence.
func notFenced(t *testing.T, rt *rbdruntime.Runtime, vol string) {
	t.Helper()
	obs, _, err := rt.FenceObligations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range obs {
		if o.Volume == vol {
			t.Fatalf("a fence of %s stands (%s): both hosts are alive and released the volume", o.Holder, o.Reason)
		}
	}
}

// mappingsOf lists this kernel's krbd mappings of volume vol (its RBD
// namespace), as rbd showmapped reports them.
func mappingsOf(t *testing.T, vol string) []string {
	t.Helper()
	out, err := exec.Command("rbd", "showmapped", "--format", "json").Output()
	if err != nil {
		t.Fatalf("rbd showmapped: %v", err)
	}
	var maps []struct {
		Namespace string `json:"namespace"`
		Device    string `json:"device"`
	}
	if err := json.Unmarshal(out, &maps); err != nil {
		t.Fatalf("rbd showmapped: %v: %s", err, out)
	}
	var devs []string
	for _, m := range maps {
		if m.Namespace == vol {
			devs = append(devs, m.Device)
		}
	}
	return devs
}
