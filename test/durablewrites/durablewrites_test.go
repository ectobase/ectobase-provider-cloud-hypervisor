// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Package durablewrites tests what this MachineRuntime promises of a
// machine's disks when it reports a live migration SUCCEEDED (ERI
// Machine.durable_writes and MIGRATION_PHASE_SUCCEEDED; cell contracts
// §13.15.8), on krbd disks whose link to Ceph is slow or dead:
//
//   - a write the guest was told is done is at the backend, though the guest
//     never flushed and the source's Ceph client is cut off at once
//     (TestToldMeansStored; TestThePageCacheLosesWrites is its counter-check)
//   - no request is outstanding at the source that the guest still waits for
//     (TestNothingOutstanding)
//   - a source that cannot get its requests answered fails the migration, and
//     its guest goes on once its disks answer (TestADrainThatCannotFinish)
//
// It runs on hostA in the NixOS VM test nix/vmtest/durable-writes.py.
package durablewrites

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
)

// machine is one case's machine: it starts on hostA and may move to hostB.
type machine struct {
	e        *environment
	src, dst *machinev1alpha1.MachineRef
	attempt  string
	endpoint string
	// images are the machine's disks; devs their devices' kernel names on
	// hostA; clients hostA's Ceph clients, which each map one image.
	images, devs, clients []string
	con                   *console
	// held are the devices, held open (boot).
	held []*os.File
}

var lastOrder atomic.Uint64

// order is the number of the next AttachVolume or DetachVolume (AttachVolumeRequest.order).
func order() uint64 { return lastOrder.Add(1) }

func volume(name, dev string) *machinev1alpha1.Volume {
	return &machinev1alpha1.Volume{Name: name, Bus: "virtio", AttachmentId: "att-" + name,
		Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: dev}}}
}

func spec(vols ...*machinev1alpha1.Volume) *machinev1alpha1.MachineSpec {
	return &machinev1alpha1.MachineSpec{
		Resources: &machinev1alpha1.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20},
		Power:     machinev1alpha1.Power_POWER_ON, Ignition: []byte("#cloud-config\n"), Volumes: vols,
	}
}

// place is the case's machine, not created yet, and its cleanup.
func place(t *testing.T, e *environment, name_ string, disks int) *machine {
	t.Helper()
	m := &machine{e: e, src: &machinev1alpha1.MachineRef{Id: unique("src"), MachineId: unique("machine"), Epoch: 1}}
	m.dst = &machinev1alpha1.MachineRef{Id: unique("dst"), MachineId: m.src.MachineId, Epoch: 2}
	m.images = []string{name_ + "-boot", name_ + "-data"}[:disks]
	for _, i := range m.images {
		m.devs = append(m.devs, name(t, e.HostA[i]))
		m.clients = append(m.clients, e.client(t, i))
		// Held open for the whole case: the kernel writes a block device's
		// cached pages back when its last user closes it, which is a flush the
		// contract does not know of. Without it the counter-check would only
		// race the source VMM's exit.
		f, err := os.Open(e.HostA[i])
		if err != nil {
			t.Fatal(err)
		}
		m.held = append(m.held, f)
		t.Cleanup(func() { _ = f.Close() })
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, d := range []struct {
			mr  machinev1alpha1.MachineRuntimeClient
			ref *machinev1alpha1.MachineRef
		}{{e.a, m.src}, {e.b, m.dst}} {
			if _, err := d.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: d.ref}); err != nil {
				t.Errorf("cleanup: DeleteMachine %s: %v", d.ref.GetId(), err)
			}
		}
	})
	// The link is the plain one again before the machines go.
	t.Cleanup(func() { link(t, "") })
	return m
}

// boot starts the case's machine on hostA, its second disk hot-plugged, and
// the guest's load args on its disks. path is the boot disk's path when not
// the image's device.
func boot(t *testing.T, e *environment, name_, path string, disks int, args string) *machine {
	t.Helper()
	m := place(t, e, name_, disks)
	if path == "" {
		path = e.HostA[m.images[0]]
	}
	if _, err := e.a.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: m.src, Mode: active, Spec: spec(volume("boot", path))}); err != nil {
		t.Fatal(err)
	}
	m.con = attach(t, e.a, m.src)
	waitText(t, m.con, "ECTOBASE-PWRBTN")
	devs := "/dev/vda"
	if disks > 1 {
		if _, err := e.a.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: m.src, Volume: volume("data", e.HostA[m.images[1]]), Order: order()}); err != nil {
			t.Fatal(err)
		}
		// The boot disk is vda and the config disk vdb.
		if _, err := m.con.ask("[ -b /dev/vdc ] && echo DISK-''HERE", reHere, time.Minute); err != nil {
			t.Fatal(err)
		}
		devs += " /dev/vdc"
	}
	link(t, "delay 100ms")
	if err := m.con.send("/ectobase-io start " + args + " " + devs); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	// The first write to an image has krbd take its exclusive lock, which it
	// may retry only after 10 s on a slow link.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		runs := true
		for _, d := range m.con.mustStatus(t) {
			if d.Errors > 0 || time.Now().After(deadline) {
				t.Fatalf("the load on %s does not run: %+v", d.Dev, d)
			}
			runs = runs && d.Acked >= 50 && (!strings.Contains(args, "-mixed") || len(d.Ops) == 4)
		}
		if runs {
			break
		}
	}
	return m
}

func waitText(t *testing.T, c *console, want string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); !strings.Contains(c.text(), want); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s on the console:\n%s", want, c.text())
		}
	}
}

func (m *machine) source(t *testing.T) *machinev1alpha1.Machine {
	t.Helper()
	resp, err := m.e.a.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: m.src.Id})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetMachine()
}

// migrate prepares hostB and starts the migration to it.
func (m *machine) migrate(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	vols := []*machinev1alpha1.Volume{volume("boot", m.e.HostB[m.images[0]])}
	if len(m.images) > 1 {
		vols = append(vols, volume("data", m.e.HostB[m.images[1]]))
	}
	if _, err := m.e.b.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: m.dst, Mode: target, Spec: spec(vols...)}); err != nil {
		t.Fatal(err)
	}
	m.attempt = unique("attempt")
	prep, err := m.e.b.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: m.dst, AttemptId: m.attempt})
	if err != nil {
		t.Fatal(err)
	}
	m.endpoint = prep.GetEndpoint()
	// Refused transiently until the guest has run --live-migration-min-uptime.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		_, err := m.e.a.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: m.src, TargetEndpoint: m.endpoint, AttemptId: m.attempt})
		if err == nil {
			return
		}
		if status.Code(err) != codes.FailedPrecondition || time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

// watch looks about every millisecond whether the source began the pause, and
// whether it sent the handover on.
type watch struct {
	stop chan struct{}
	wg   sync.WaitGroup

	pausing, forwarded time.Time
}

func (m *machine) watch() *watch {
	w := &watch{stop: make(chan struct{})}
	from := len(events(m.src.Id))
	w.wg.Go(func() {
		for {
			select {
			case <-w.stop:
				return
			case <-time.After(time.Millisecond):
			}
			if w.pausing.IsZero() && chapi.LastOf(events(m.src.Id), from, "pausing") != "" {
				w.pausing = time.Now()
			}
			if w.forwarded.IsZero() {
				// The file's own time: no later than it stood.
				if fi, err := os.Stat(filepath.Join(stateDir, "vm", m.src.Id, migration.ForwardedFile)); err == nil {
					w.forwarded = fi.ModTime()
				}
			}
		}
	})
	return w
}

func (w *watch) end() { close(w.stop); w.wg.Wait() }

// succeeded waits for SUCCEEDED, cuts the source's clients off at once, and
// checks that they are.
func (m *machine) succeeded(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Millisecond) {
		mig := m.source(t).GetMigration()
		if mig.GetPhase() == phSucceeded {
			if !mig.GetTransferStarted() {
				t.Errorf("SUCCEEDED without transfer_started: %v", mig)
			}
			break
		}
		if mig.GetPhase() != phRunning || time.Now().After(deadline) {
			t.Fatalf("the migration is %v, want SUCCEEDED; events %v", mig, events(m.src.Id))
		}
	}
	at := time.Now()
	m.e.cutOff(t, m.clients...)
	t.Logf("SUCCEEDED; the source's Ceph clients %v were cut off within %s, nothing flushed or unmapped", m.clients, time.Since(at).Round(time.Millisecond))
	for _, i := range m.images {
		if err := readDirect(m.e.HostA[i]); err == nil {
			t.Fatalf("hostA still reads %s after its client was cut off", i)
		}
	}
}

// readDirect reads a device's first block past the page cache.
func readDirect(dev string) error {
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_DIRECT, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	b, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Munmap(b) }()
	_, err = f.ReadAt(b, 0)
	return err
}

// promote resumes the guest on hostB and opens its console there.
func (m *machine) promote(t *testing.T) *console {
	t.Helper()
	resp, err := m.e.b.Promote(t.Context(), &machinev1alpha1.PromoteRequest{Ref: m.dst, AttemptId: m.attempt})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetMachine().GetState(); got != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("the promoted machine is %v", got)
	}
	return attach(t, m.e.b, m.dst)
}

// goesOn checks the load on con: every kind of request completes, none is
// older than the time since, no error, and no number missing.
func goesOn(t *testing.T, con *console, kinds ...string) {
	t.Helper()
	before := con.mustStatus(t)
	start := time.Now()
	time.Sleep(10 * time.Second)
	after := con.mustStatus(t)
	for i, d := range after {
		t.Logf("%s: %+v", d.Dev, d)
		for _, k := range kinds {
			if d.Ops[k] <= before[i].Ops[k] {
				t.Errorf("%s: no %s completes (%d, %d)", d.Dev, k, before[i].Ops[k], d.Ops[k])
			}
		}
		// A request of the time before the first status would be older.
		if age := time.Duration(d.OldestMs) * time.Millisecond; age >= time.Since(start) || age > 8*time.Second {
			t.Errorf("%s: a %s hangs since %s", d.Dev, d.OldestKind, age)
		}
		if d.Errors != 0 {
			t.Errorf("%s: %d requests failed, the first: %s", d.Dev, d.Errors, d.FirstError)
		}
		// Up to one number per writer may be taken and not issued yet.
		if d.Gaps > 16 || d.Acked < before[i].Acked {
			t.Errorf("%s: the counter has gaps: %+v", d.Dev, d)
		}
	}
}

func stored(t *testing.T, con *console) {
	t.Helper()
	for _, v := range con.verify(t) {
		t.Logf("%s: %d acknowledged blocks read back, %d lost", v.Dev, v.Checked, v.Lost)
		if v.Error != "" || v.Lost != 0 || v.Checked < 100 {
			t.Errorf("%s: %+v, want every acknowledged block", v.Dev, v)
		}
	}
}

// TestToldMeansStored: the guest writes without a flush and only its memory
// knows what was acknowledged. The source's Ceph client is cut off as soon as
// the migration SUCCEEDED; every acknowledged block is there on hostB.
func TestToldMeansStored(t *testing.T) {
	m := boot(t, load(t), "told", "", 1, "-writers 16")
	if !m.source(t).GetDurableWrites() {
		t.Error("durable_writes is false of a machine whose only disk is a block device opened O_DIRECT")
	}
	m.migrate(t)
	m.succeeded(t)
	if !m.source(t).GetDurableWrites() {
		t.Error("durable_writes of the source is gone once it SUCCEEDED, when it is needed")
	}
	con := m.promote(t)
	stored(t, con)
	goesOn(t, con, "write")
}

// TestThePageCacheLosesWrites is TestToldMeansStored's counter-check: the
// same, with the disk opened through the page cache, loses acknowledged
// writes. Were it not to, TestToldMeansStored would prove nothing.
func TestThePageCacheLosesWrites(t *testing.T) {
	e := load(t)
	// Through the page cache nothing slows a write: fewer writers.
	m := boot(t, e, "cached", e.Cached, 1, "-writers 4 -pause 20ms")
	if m.source(t).GetDurableWrites() {
		t.Error("durable_writes is true of a machine whose disk goes through the page cache")
	}
	m.migrate(t)
	m.succeeded(t)
	con := m.promote(t)
	for _, v := range con.verify(t) {
		t.Logf("%s: %d acknowledged blocks read back, %d lost, the first number %d", v.Dev, v.Checked, v.Lost, v.First)
		if v.Error != "" || v.Lost == 0 {
			t.Errorf("%s: %+v: no acknowledged write was lost, so the test finds nothing", v.Dev, v)
		}
	}
	if resp, err := e.b.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: m.dst.Id}); err != nil || resp.GetMachine().GetDurableWrites() {
		t.Errorf("the target, whose VMM took the source's page cache setting over, reports durable_writes: %v, %v", resp.GetMachine(), err)
	}
}

// TestNothingOutstanding: writes, reads, flushes and discards on two disks,
// one of them hot-plugged, are outstanding when the pause begins. At
// SUCCEEDED the source's devices have none, and on hostB none hangs and the
// counters go on without a gap. Several rounds: what is outstanding when the
// pause begins differs.
func TestNothingOutstanding(t *testing.T) {
	for i := range 5 {
		t.Run(fmt.Sprint(i+1), func(t *testing.T) { nothingOutstanding(t, fmt.Sprintf("mixed%d", i+1)) })
	}
}

func nothingOutstanding(t *testing.T, image string) {
	t.Helper()
	m := boot(t, load(t), image, "", 2, "-writers 16 -mixed")
	if !m.source(t).GetDurableWrites() {
		t.Error("durable_writes is false with a second disk hot-plugged O_DIRECT")
	}
	before := m.con.mustStatus(t)
	for _, d := range before {
		for _, k := range []string{"write", "read", "flush", "discard"} {
			if d.Ops[k] == 0 {
				t.Fatalf("%s: no %s ran: %+v", d.Dev, k, d)
			}
		}
	}
	vmm := vmmPID(t, m.src.Id)
	trace(t)
	w := m.watch()
	m.migrate(t)
	m.succeeded(t)
	w.end()
	if w.forwarded.IsZero() {
		t.Fatal("the source left no complete-forwarded")
	}
	drained := m.nothingOutstanding(t, vmm, monotonic(t, w.pausing), monotonic(t, w.forwarded))
	t.Logf("requests of the VMM that ended between the pause and the handover: %v; pause to handover %s", drained, w.forwarded.Sub(w.pausing).Round(time.Millisecond))
	for _, d := range m.devs {
		if drained[d] == 0 {
			t.Errorf("no request on %s ended between the pause and the handover: the drain had nothing to do", d)
		}
	}
	con := m.promote(t)
	if resp, err := m.e.b.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: m.dst.Id}); err != nil || !resp.GetMachine().GetDurableWrites() {
		t.Errorf("the promoted target reports no durable_writes: %v, %v", resp.GetMachine(), err)
	}
	goesOn(t, con, "write", "read", "flush", "discard")
	stored(t, con)
}

// nothingOutstanding checks in the trace that everything the source's VMM
// submitted for its guest had completed when the source sent the handover on,
// and that it submitted nothing after. The second view is the block layer's:
// no request on m's devices was outstanding then, whoever's, and the VMM
// issued none after (others may: udev probes a disk its writer closed). The
// third is the kernel's log: no write failed as the client was cut off.
// It returns by device how many of the VMM's requests ended after pausing: what
// the drain waited for.
func (m *machine) nothingOutstanding(t *testing.T, vmm int, pausing, forwarded time.Duration) map[string]int {
	t.Helper()
	lines := endTrace(t)
	count, late := map[string]map[string]int{}, map[string]int{}
	var done time.Duration
	for _, s := range submissions(t, lines, vmm) {
		if s.start >= forwarded || s.done == 0 || s.done >= forwarded {
			t.Errorf("PRODUCT BUG? the VMM's %s, submitted %s and completed %s, was outstanding when the handover was sent (%s):\n%s", s.op, s.start, s.done, forwarded, s.line)
		}
		if count[s.disk] == nil {
			count[s.disk] = map[string]int{}
		}
		count[s.disk][s.op]++
		if s.start > forwarded-time.Second {
			late[s.op]++
		}
		done = max(done, s.done)
	}
	t.Logf("the VMM's submissions by disk: %v; in the last second before the handover: %v; the last completed %s before it", count, late, forwarded-done)
	disks := 0
	for d, ops := range count {
		if !strings.HasPrefix(d, "vol-") {
			continue
		}
		disks++
		for _, op := range []string{"READV", "WRITEV", "FSYNC", "DISCARD", "NOP"} {
			if ops[op] == 0 {
				t.Errorf("%s: no %s in the trace", d, op)
			}
		}
	}
	if disks != len(m.devs) {
		t.Errorf("the trace has %d disks, want %d", disks, len(m.devs))
	}
	ours, others, drained := 0, map[string]int{}, map[string]int{}
	var last time.Duration
	for _, r := range requests(t, lines, m.devs) {
		if r.tgid == vmm {
			ours++
			last = max(last, r.done)
			if r.done > pausing {
				drained[r.dev]++
			}
		}
		switch {
		case r.start < forwarded && (r.done == 0 || r.done >= forwarded):
			t.Errorf("outstanding when the handover was sent (%s): %s", forwarded, r)
		case r.start >= forwarded && (r.tgid == vmm || r.tgid < 0):
			t.Errorf("issued after the handover was sent (%s), by the VMM or by nobody known: %s", forwarded, r)
		case r.start >= forwarded:
			others[r.dev+" "+r.kind+" of "+r.comm]++
		}
	}
	if w := failedWrites(t, m.devs, forwarded); len(w) > 0 {
		t.Errorf("writes failed as the source was cut off after the handover:\n%s", strings.Join(w, ""))
	}
	if ours < 20 { // the guest makes some 20 a second: is the trace whole?
		t.Errorf("the trace has only %d requests of the VMM %d", ours, vmm)
	}
	t.Logf("%d requests of the VMM, the last done %s before the handover was sent; others' after it: %v", ours, forwarded-last, others)
	return drained
}

// standstill cuts hostA's link, migrates, and waits until the source's
// cloud-hypervisor gave its drain up.
func (m *machine) standstill(t *testing.T) {
	t.Helper()
	from := len(events(m.src.Id))
	link(t, "loss 100%")
	time.Sleep(2 * time.Second)
	for _, d := range m.devs {
		if inflight(d) <= 0 {
			t.Fatalf("%s has nothing outstanding on a dead link", d)
		}
	}
	m.migrate(t)
	for deadline := time.Now().Add(3 * time.Minute); chapi.LastOf(events(m.src.Id), from, chapi.EventMigrationFailed) == ""; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the send did not fail: %v", events(m.src.Id))
		}
	}
	t.Logf("%s cloud-hypervisor's send failed; its events: %s", time.Now().Format("15:04:05.000"), names(events(m.src.Id)[from:]))
}

func names(ev []chapi.Event) string {
	var s []string
	for _, e := range ev {
		s = append(s, fmt.Sprintf("%s@%.1f", e.Event, e.Timestamp.Since().Seconds()))
	}
	return strings.Join(s, " ")
}

// stands checks that the migration is FAILED, the machine PAUSED, and the
// cause named, and for d that this stays so.
func (m *machine) stands(t *testing.T, d time.Duration) {
	t.Helper()
	m.waitPhase(t, phFailed, 30*time.Second)
	for end := time.Now().Add(d); ; time.Sleep(200 * time.Millisecond) {
		got := m.source(t)
		if got.GetMigration().GetTransferStarted() {
			// Central would keep the target, and wait without end.
			t.Fatalf("the failed migration says that the transfer started: %v", got.GetMigration())
		}
		if got.GetMigration().GetPhase() != phFailed || !strings.Contains(got.GetMigration().GetMessage(), "stands still") ||
			got.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_PAUSED || got.GetPower() != machinev1alpha1.Power_POWER_ON {
			// Not fatal: a runtime without the repair is to show what becomes of
			// the guest.
			t.Errorf("with the link dead the source is %v, power %v, migration %v; want PAUSED, on, and FAILED for its standstill", got.GetState(), got.GetPower(), got.GetMigration())
			return
		}
		if time.Now().After(end) {
			return
		}
	}
}

// waitPhase waits until the source's migration is want.
func (m *machine) waitPhase(t *testing.T, want machinev1alpha1.MigrationPhase, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	for {
		mig := m.source(t).GetMigration()
		if mig.GetPhase() == want {
			t.Logf("%s after %s: %q", want, time.Since(start).Round(100*time.Millisecond), mig.GetMessage())
			return
		}
		if mig.GetPhase() != phRunning && mig.GetPhase() != phRequested {
			t.Fatalf("the migration is %v, want %v", mig, want)
		}
		if time.Since(start) > timeout {
			t.Fatalf("the migration is %v after %s, want %v; events %s", mig, timeout, want, names(events(m.src.Id)))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// neverReceived checks that hostB never got the guest.
func (m *machine) neverReceived(t *testing.T) {
	t.Helper()
	if marker(m.src.Id, migration.ForwardedFile) || marker(m.src.Id, migration.AckedFile) {
		t.Error("the source sent the handover on")
	}
	if _, err := m.e.b.Promote(t.Context(), &machinev1alpha1.PromoteRequest{Ref: m.dst, AttemptId: m.attempt}); err == nil {
		t.Error("hostB could promote a guest it was never handed")
	}
}

func restart(t *testing.T) {
	t.Helper()
	sh(t, "systemctl stop machineruntime; while systemctl is-active -q machineruntime; do sleep 0.1; done; /usr/local/bin/start-machineruntime; "+
		"for i in $(seq 300); do [ -S /run/ectobase/eri/machine.sock ] && exit 0; sleep 0.1; done; exit 1")
	time.Sleep(time.Second)
}

// staysWithoutTheRuntime brings the link back while the runtime is stopped:
// the disks answer everything, and cloud-hypervisor leaves the vCPUs stopped
// all the same. So it is the runtime that lets the guest go on, which is
// started again at the end.
func (m *machine) staysWithoutTheRuntime(t *testing.T) {
	t.Helper()
	sh(t, "systemctl stop machineruntime; while systemctl is-active -q machineruntime; do sleep 0.1; done")
	c := chapi.New(filepath.Join(stateDir, "vm", m.src.Id, "api.sock"))
	c.Timeout = 2 * time.Minute // it answers once a vm.pause in progress gave up
	info, err := c.Info(t.Context())
	if err != nil || info.State != chapi.StateRunning {
		t.Fatalf("cloud-hypervisor says %+v, %v, want Running", info, err)
	}
	link(t, "delay 100ms")
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		left := 0
		for _, d := range m.devs {
			left += inflight(d)
		}
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests are still outstanding with the link back", left)
		}
	}
	pid := vmmPID(t, m.src.Id)
	before := vcpuTime(t, pid)
	time.Sleep(30 * time.Second)
	ran := vcpuTime(t, pid) - before
	if info, err = c.Info(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Logf("30 s after the disks answered, without the runtime: vm.info says %s, the vCPUs ran %d ticks, events %s", info.State, ran, names(events(m.src.Id)))
	if ran != 0 {
		t.Errorf("the vCPUs ran %d ticks: cloud-hypervisor lets the guest go on itself", ran)
	}
	restart(t)
}

// goesOnBeing waits until the source is want.
func (m *machine) goesOnBeing(t *testing.T, want machinev1alpha1.MachineState) {
	t.Helper()
	start := time.Now()
	for ; m.source(t).GetState() != want; time.Sleep(100 * time.Millisecond) {
		if time.Since(start) > 2*time.Minute {
			t.Fatalf("the source is %v, want %v; events %s", m.source(t), want, names(events(m.src.Id)))
		}
	}
	if mig := m.source(t).GetMigration(); mig.GetPhase() != phFailed || mig.GetTransferStarted() {
		t.Errorf("the migration is %v, want FAILED without transfer_started", mig)
	}
	t.Logf("%v after %s, migration %v", want, time.Since(start).Round(100*time.Millisecond), m.source(t).GetMigration())
}

// TestADrainThatCannotFinish: the link is dead before the pause. The
// migration never succeeds: it is FAILED at once, and the machine PAUSED,
// across a restart of the runtime too; once the link is back the guest goes
// on.
func TestADrainThatCannotFinish(t *testing.T) {
	m := boot(t, load(t), "dead", "", 2, "-writers 16 -mixed")
	m.standstill(t)
	m.stands(t, 10*time.Second)
	restart(t)
	m.stands(t, 20*time.Second)
	// No device changes and no other attempt beside it.
	if _, err := m.e.a.DetachVolume(t.Context(), &machinev1alpha1.DetachVolumeRequest{Ref: m.src, Name: "data", Order: order()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DetachVolume while the guest stands still: %v, want FAILED_PRECONDITION", err)
	}
	if _, err := m.e.a.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: m.src, TargetEndpoint: m.endpoint, AttemptId: unique("attempt")}); err == nil {
		t.Error("another attempt started beside it")
	}
	m.staysWithoutTheRuntime(t)
	m.goesOnBeing(t, machinev1alpha1.MachineState_MACHINE_STATE_RUNNING)
	m.neverReceived(t)
	con := attach(t, m.e.a, m.src)
	goesOn(t, con, "write", "read", "flush", "discard")
	stored(t, con)
	t.Logf("the source's events: %s", names(events(m.src.Id)))
}

// TestPowerOffEndsAStandstill: with the link dead for good, a power off ends
// the machine after its graceful timeout, and its guest never ran again.
func TestPowerOffEndsAStandstill(t *testing.T) {
	m := boot(t, load(t), "poweroff", "", 1, "-writers 16")
	m.standstill(t)
	m.stands(t, 2*time.Second)
	m.neverReceived(t)
	if _, err := m.e.a.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: m.src, TargetEndpoint: m.endpoint, AttemptId: unique("attempt")}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("Migrate while the guest still stands still: %v, want FAILED_PRECONDITION", err)
	}
	vmm := vmmPID(t, m.src.Id)
	if took := m.powerOff(t); took < gracefulStop {
		t.Errorf("stopped after %s, before the graceful timeout %s", took, gracefulStop)
	}
	m.ended(t, "reported ended", vmm)
	if text := m.con.text(); strings.Contains(text, "ECTOBASE-POWEROFF") {
		t.Error("the guest ran again")
	}
	if ev := chapi.LastOf(events(m.src.Id), 0, chapi.EventResumed, "booted"); ev != "booted" {
		t.Errorf("the guest was resumed: %s", names(events(m.src.Id)))
	}
}

// gracefulStop is the runtimes' --graceful-stop-timeout, its default.
const gracefulStop = time.Minute

// TestAPoweredOffGuestShutsDownCleanly: the link is back within the graceful
// timeout of a power off. The guest goes on, sees the power button, and shuts
// itself down.
func TestAPoweredOffGuestShutsDownCleanly(t *testing.T) {
	m := boot(t, load(t), "clean", "", 1, "-writers 16")
	m.standstill(t)
	m.stands(t, 2*time.Second)
	back := time.AfterFunc(5*time.Second, func() { link(t, "delay 100ms") })
	defer back.Stop()
	if took := m.powerOff(t); took >= gracefulStop {
		t.Errorf("stopped only after %s: not by the guest", took)
	}
	if got := m.source(t).GetState(); got != machinev1alpha1.MachineState_MACHINE_STATE_STOPPED {
		t.Errorf("the machine is %v, want STOPPED", got)
	}
	if text := m.con.text(); !strings.Contains(text, "ECTOBASE-POWEROFF") {
		t.Error("the guest did not say that it saw the power button")
	}
	t.Logf("the source: %v; events %s", m.source(t), names(events(m.src.Id)))
}

// powerOff powers the source off, and returns how long that took.
func (m *machine) powerOff(t *testing.T) time.Duration {
	t.Helper()
	start := time.Now()
	if _, err := m.e.a.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: m.src, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	for {
		switch st := m.source(t).GetState(); st {
		case machinev1alpha1.MachineState_MACHINE_STATE_STOPPED, machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED:
			t.Logf("%v %s after POWER_OFF", st, time.Since(start).Round(100*time.Millisecond))
			return time.Since(start)
		}
		if time.Since(start) > 4*time.Minute {
			t.Fatalf("the machine is %v %s after POWER_OFF; events %s", m.source(t), time.Since(start), names(events(m.src.Id)))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestDeleteEndsAStandstill: with the link still dead, DeleteMachine ends
// the machine.
func TestDeleteEndsAStandstill(t *testing.T) {
	m := boot(t, load(t), "delete", "", 1, "-writers 16")
	m.standstill(t)
	m.stands(t, 2*time.Second)
	vmm := vmmPID(t, m.src.Id)
	start := time.Now()
	for {
		_, err := m.e.a.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: m.src})
		if err == nil {
			break
		}
		t.Logf("DeleteMachine after %s: %v", time.Since(start).Round(100*time.Millisecond), err)
		if time.Since(start) > 3*time.Minute {
			t.Fatal("the machine cannot be deleted")
		}
		time.Sleep(time.Second)
	}
	t.Logf("deleted within %s", time.Since(start).Round(100*time.Millisecond))
	m.ended(t, "deleted", vmm)
	if out := sh(t, "systemctl list-units --all --plain --no-legend 'ectobase-vm-"+m.src.Id+"*'"); strings.TrimSpace(out) != "" {
		t.Errorf("units are left: %s", out)
	}
}

// TestAFencedGuestIsPoweredOff: the source's Ceph client is cut off for good
// while its guest stands still. Whatever its disks then answer, a power off
// ends the machine.
func TestAFencedGuestIsPoweredOff(t *testing.T) {
	m := boot(t, load(t), "fenced", "", 1, "-writers 16")
	m.standstill(t)
	m.stands(t, 2*time.Second)
	m.e.cutOff(t, m.clients...)
	link(t, "delay 100ms")
	time.Sleep(90 * time.Second)
	got := m.source(t)
	// The fence answers its requests, with errors: it may run, or still stand.
	t.Logf("90 s after the fence: %v, migration %v; outstanding %d; events %s", got.GetState(), got.GetMigration(), inflight(m.devs[0]), names(events(m.src.Id)))
	if got.GetMigration().GetPhase() == phSucceeded {
		t.Fatal("the migration of a fenced source SUCCEEDED")
	}
	m.powerOff(t)
}
