// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Package endtoend moves a machine whose boot disk is a ceph-rbd volume of
// provider-ceph, staged by its krbd VolumePlugin as a block device, between
// two hosts as core would: live, a live migration cancelled before the
// hand-off, and offline after a Fence. It runs in the NixOS VM test
// (nix/vmtest/e2e.py) on hostA, which reaches hostB's providers through
// forwarded sockets (ECTOBASE_E2E_HOST_B_*).
package endtoend

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	volumepluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/volumeplugin/v1alpha1"
	volumeruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/volumeruntime/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"

	"github.com/ectobase/ectobase-provider-ceph/pkg/rbdruntime"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/eritest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/runtime"
)

const (
	active = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE
	target = corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET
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
// on the storage network.
type host struct {
	name  string
	addr  string
	vn    volumepluginv1alpha1.VolumePluginClient
	mr    machinev1alpha1.MachineRuntimeClient
	id    identityv1alpha1.IdentityClient
	probe string
}

// incarnation is the host as a binding names it. It does not reboot in the
// test: its UID stays.
func (h *host) incarnation() *corev1alpha1.HostIncarnation {
	return &corev1alpha1.HostIncarnation{Name: h.name, Uid: h.name + "-uid"}
}

// dialHost connects to the sockets the VM test names in
// ECTOBASE_E2E_<NAME>_MACHINE and _VOLUME; _PROBE is the host:port of its
// guest probe, _ADDRESS its storage-network IP.
func dialHost(t *testing.T, name string) *host {
	t.Helper()
	env := "ECTOBASE_E2E_" + strings.ToUpper(name)
	machine, volume, probe, addr := os.Getenv(env+"_MACHINE"), os.Getenv(env+"_VOLUME"), os.Getenv(env+"_PROBE"), os.Getenv(env+"_ADDRESS")
	if machine == "" || volume == "" || probe == "" || addr == "" {
		t.Skipf("%s_MACHINE, _VOLUME, _PROBE and _ADDRESS are not set: run in the NixOS VM test (make test-vm)", env)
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
		name: name, addr: addr, vn: volumepluginv1alpha1.NewVolumePluginClient(vc),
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

// console collects an Exec session's output.
type console struct {
	stream machinev1alpha1.MachineRuntime_ExecClient
	mu     sync.Mutex
	out    strings.Builder
}

func (h *host) exec(t *testing.T, ref *machinev1alpha1.MachineRef) *console {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, err := h.mr.Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ExecRequest{Input: &machinev1alpha1.ExecRequest_Start{Start: &machinev1alpha1.ExecStart{Ref: ref}}}); err != nil {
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
	if err := c.stream.Send(&machinev1alpha1.ExecRequest{Input: &machinev1alpha1.ExecRequest_Stdin{Stdin: []byte(line + "\n")}}); err != nil {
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
// disk. It live-migrates to hostB (each host its own mapping and kernel
// client, the image's exclusive lock handed over); a live migration back
// is cancelled before the hand-off and the machine runs on, on hostB; then
// it moves offline to hostA (stop, Fence, a new epoch). At each step the
// guest's counter goes on from where it was, and at the end the guest
// verifies every block it wrote. The guest never runs on both hosts at
// once.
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

	rt, err := rbdruntime.New(rbdruntime.Config{ConfPath: c.conf, KeyringPath: c.keyring, Pool: pool, StateDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)})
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

	// stage publishes the volume to a new attachment, authorizes h for it
	// (its first and only binding) and stages it there with the credential
	// that answers, as core's volumeprovider and computelet do; it returns
	// the machine's boot volume, the attachment and the release (Unstage,
	// then Unpublish). The release's holderReleased is core's
	// holder_released: true only for a release after the holder's own
	// Unstage, as the cell confirms it (LM5).
	stage := func(h *host, epoch int64, mode corev1alpha1.GrantMode) (*machinev1alpha1.Volume, string, func(holderReleased bool)) {
		t.Helper()
		att := unique("att")
		pub, err := vr.Publish(ctx, &volumeruntimev1alpha1.PublishRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch, Mode: mode})
		if err != nil {
			t.Fatalf("Publish at epoch %d: %v", epoch, err)
		}
		if len(pub.GetConnection().GetCredential()) != 0 {
			t.Fatalf("Publish at epoch %d answered a credential before a host was authorized", epoch)
		}
		auth, err := vr.AuthorizeHost(ctx, &volumeruntimev1alpha1.AuthorizeHostRequest{
			AttachmentId: att, VolumeId: vol, Epoch: epoch, Mode: mode,
			Host: h.incarnation(), Addresses: []string{h.addr}, CellUid: "cell-uid",
			InstanceUid: unique("instance"), MachineEpoch: epoch, BindingRevision: bindingRevision,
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
		var once sync.Once
		release := func(holderReleased bool) {
			once.Do(func() {
				deadline := time.Now().Add(time.Minute)
				unstaged := false
				for {
					_, err := h.vn.Unstage(context.Background(), &volumepluginv1alpha1.UnstageRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch})
					if unstaged = err == nil; unstaged || time.Now().After(deadline) {
						break
					}
					time.Sleep(500 * time.Millisecond)
				}
				_, err := vr.Unpublish(context.Background(), &volumeruntimev1alpha1.UnpublishRequest{AttachmentId: att, VolumeId: vol, Epoch: epoch,
					HolderReleased: holderReleased && unstaged})
				if holderReleased && (!unstaged || err != nil) {
					t.Errorf("the release of %s on %s: unstaged %v, Unpublish %v", att, h.name, unstaged, err)
				}
			})
		}
		t.Cleanup(func() { release(false) })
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

	// Epoch 1 on hostA; the guest counts.
	m1 := ref(1)
	root1, att1, release1 := stage(a, 1, active)
	create(a, m1, active, spec(root1))
	a.wait(t, m1.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	conA := a.exec(t, m1)
	conA.waitFor(t, regexp.MustCompile(`ECTOBASE-COUNTER-VERIFIED 0`), 0)
	conA.started(t)
	// The probes see the guest, on hostA only; from now on it never runs
	// on both hosts.
	running(t, a, m1.Id, a, b)
	neverTwo(t, a, b)
	// The counter writes on before the move.
	conA.advances(t, conA.counter(t)+10)

	// Live to hostB at epoch 2 (live-migration plan LM5): the target is
	// staged read-only and receives paused; the storage handoff
	// (VolumeRuntime.Promote, then VolumePlugin.Promote) precedes the
	// runtime Promote, as core's computelet orders them; then the source
	// is retired, and its writer-handoff fence released on core's
	// holder_released.
	m2 := ref(2)
	root2, att2, _ := stage(b, 2, target)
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

	// The storage handoff, before the runtime Promote.
	if n := handoffObligations(t, rt, vol, att1); n != 0 {
		t.Fatalf("%d writer-handoff obligations of the source before its handoff", n)
	}
	t0 := time.Now()
	if _, err := vr.Promote(ctx, &volumeruntimev1alpha1.PromoteRequest{AttachmentId: att2, VolumeId: vol, Epoch: 2,
		Host: b.incarnation(), BindingRevision: bindingRevision}); err != nil {
		t.Fatal(err)
	}
	runtimePromote := time.Since(t0)
	fenced := handoffObligations(t, rt, vol, att1)
	if fenced == 0 {
		t.Fatal("no writer-handoff obligation cuts the source's client off after VolumeRuntime.Promote")
	}
	t0 = time.Now()
	if _, err := b.vn.Promote(ctx, &volumepluginv1alpha1.PromoteRequest{AttachmentId: att2, VolumeId: vol, Epoch: 2, Host: b.incarnation()}); err != nil {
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
	// After the hand-off a cancel changes nothing: core rolls forward.
	if c, err := a.mr.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: m1, AttemptId: "e2e-attempt-1", TargetEndpoint: endpoint1}); err != nil || c.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("CancelMigration after the hand-off: %v, %v", c, err)
	}
	running(t, b, m2.Id, a, b)
	conB := b.exec(t, m2)
	after := conB.counter(t)
	if after < frozen {
		t.Fatalf("the counter on hostB: %d frozen on the volume, %d after the resume", frozen, after)
	}
	later := conB.advances(t, after)
	t.Logf("counter: %d on hostA before the move, %d on the volume while paused, %d on hostB after the resume, then %d", before, frozen, after, later)
	t.Logf("handoff: VolumeRuntime.Promote %v (%d obligations), VolumePlugin.Promote %v, MachineRuntime.Promote %v; paused %v from SUCCEEDED to RUNNING (with a 3 s hold)",
		runtimePromote.Round(time.Millisecond), fenced, pluginPromote.Round(time.Millisecond), machinePromote.Round(time.Millisecond), resumed.Sub(succeeded).Round(time.Millisecond))

	// The source retires: its machine goes, its staging is unstaged
	// (unmapped), and core unpublishes it with holder_released, which
	// releases its writer-handoff obligations.
	if _, err := a.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: m1}); err != nil {
		t.Fatal(err)
	}
	release1(true)
	if mapped := mappingsOf(t, vol); len(mapped) != 0 {
		t.Fatalf("hostA still maps the volume after the source's Unstage: %v", mapped)
	}
	if n := handoffObligations(t, rt, vol, att1); n != 0 {
		t.Fatalf("%d writer-handoff obligations of the retired source after its holder_released Unpublish", n)
	}
	t.Logf("the source retired: unmapped on hostA, %d writer-handoff obligations released on holder_released", fenced)
	if later2 := conB.advances(t, later); later2 <= later {
		t.Fatalf("the guest stopped writing after the source's release: %d, then %d", later, later2)
	}

	// Live back to hostA at epoch 3, cancelled before the hand-off: the
	// migration stream is slowed by policing hostA's ingress to 40 Mbit/s.
	if out, err := exec.Command("sh", "-c", "tc qdisc add dev eth1 handle ffff: ingress && tc filter add dev eth1 parent ffff: protocol ip u32 match u32 0 0 police rate 40mbit burst 256k drop").CombinedOutput(); err != nil {
		t.Fatalf("slowing hostA's ingress: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tc", "qdisc", "del", "dev", "eth1", "ingress").Run() })
	m3 := ref(3)
	root3, _, release3 := stage(a, 3, target)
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
	release3(false)
	b.wait(t, m2.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	running(t, b, m2.Id, a, b)
	n1 := conB.counter(t)
	n2 := conB.advances(t, n1)
	t.Logf("counter on hostB after the rollback: %d, then %d", n1, n2)

	// Offline to hostA at epoch 4: stop, Fence, a new epoch.
	from := len(conB.output())
	if _, err := b.mr.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: m2, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	b.wait(t, m2.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	m, _ := conB.waitFor(t, regexp.MustCompile(`ECTOBASE-COUNTER-STOPPED (\d+)`), from)
	stopped := m[1]
	if _, err := vr.Fence(ctx, &volumeruntimev1alpha1.FenceRequest{VolumeId: vol, UpToEpoch: 2, Reason: "migration"}); err != nil {
		t.Fatal(err)
	}
	m4 := ref(4)
	root4, _, _ := stage(a, 4, active)
	create(a, m4, active, spec(root4))
	if _, err := b.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: m2}); err != nil {
		t.Fatal(err)
	}
	a.wait(t, m4.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	conA4 := a.exec(t, m4)
	got, _ := conA4.waitFor(t, regexp.MustCompile(`ECTOBASE-COUNTER-(VERIFIED|BAD) (\d+)`), 0)
	if got[1] != "VERIFIED" || got[2] != stopped {
		t.Fatalf("on hostA the counter is %s %s, want VERIFIED %s", got[1], got[2], stopped)
	}
	t.Logf("offline to hostA: STOPPED %s on hostB, VERIFIED %s on hostA", stopped, got[2])
	running(t, a, m4.Id, a, b)
}

// handoffObligations counts the standing fence obligations a writer
// handoff left for attachment att of volume vol (provider-ceph: holder
// attachment/<att>, reason WriterHandoff).
func handoffObligations(t *testing.T, rt *rbdruntime.Runtime, vol, att string) int {
	t.Helper()
	obs, _, err := rt.FenceObligations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, o := range obs {
		if o.Volume == vol && o.Holder == "attachment/"+att && o.Reason == "WriterHandoff" {
			n++
		}
	}
	return n
}

// mappingsOf lists this host's krbd mappings of volume vol (its RBD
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
