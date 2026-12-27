// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// guestRuns reports whether machine id's guest runs: its VMM runs and its
// event monitor's last word on the VM's vCPUs is booted or resumed.
// vm.info is no evidence: during a send it repeats the state from before
// the send.
func (h *host) guestRuns(id string) bool {
	st, err := h.cfg.Launcher.Status(context.Background(), id)
	if err != nil || st.State != launcher.Running {
		return false
	}
	events, _ := chapi.ReadEvents(filepath.Join(h.cfg.StateDir, "vm", id, eventsFile))
	switch chapi.LastOf(events, 0, "booted", "resumed", "paused", "shutdown", "deleted", chapi.EventMigrationReceiveFailed) {
	case "booted", "resumed":
		return true
	}
	return false
}

// guests counts the guests of the pair that run.
func (p *pair) guests() int {
	n := 0
	if p.src.guestRuns(p.sref.Id) {
		n++
	}
	if p.dst.guestRuns(p.dref.Id) {
		n++
	}
	return n
}

// neverTwo samples both VMMs until the test ends and fails it if the
// guest ever ran on both at once (in two samples in a row: the event
// monitor writes a moment late).
func (p *pair) neverTwo(t *testing.T) {
	t.Helper()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	two, run := 0, 0
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			if p.guests() == 2 {
				if run++; run >= 2 {
					two++
				}
			} else {
				run = 0
			}
		}
	})
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
		if two > 0 {
			t.Errorf("the guest ran on both hosts at once (%d samples)", two)
		}
	})
}

// vmmPid is the pid of machine id's VMM.
func (h *host) vmmPid(t *testing.T, id string) int {
	t.Helper()
	ping, err := h.srv.client(id).Ping(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return int(ping.Pid)
}

// marker reports whether machine id's directory holds the relay marker
// name.
func (h *host) marker(id, name string) bool {
	_, err := os.Stat(filepath.Join(h.cfg.StateDir, "vm", id, name))
	return err == nil
}

// startSlowly starts a slow migration of a running counter guest of
// memory bytes, and waits until it is under way.
func startSlowly(t *testing.T, memory int64) (*pair, string) {
	t.Helper()
	p := newPair(t, counterSpec(t, memory))
	p.slowly()
	p.src.console(t, p.sref).WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	p.neverTwo(t)
	endpoint := p.prepare(t)
	p.migrate(t, endpoint)
	time.Sleep(3 * time.Second)
	if !p.src.guestRuns(p.sref.Id) {
		t.Fatal("the source's guest does not run during the send")
	}
	return p, endpoint
}

// receivedAtTarget checks a target that received the guest: PAUSED,
// RECEIVED_PAUSED of p's attempt, its guest not running; and that the
// guest runs nowhere else.
func (p *pair) receivedAtTarget(t *testing.T) {
	t.Helper()
	p.dst.wait(t, p.dref.Id, "the target PAUSED", func(m *machinev1alpha1.Machine) bool {
		return m.GetState() == machinev1alpha1.MachineState_MACHINE_STATE_PAUSED &&
			m.GetReceive().GetState() == machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_RECEIVED_PAUSED && m.GetReceive().GetAttemptId() == p.attempt
	})
	if n := p.guests(); n != 0 {
		t.Fatalf("%d guests run before the Promote, want none", n)
	}
}

// promote promotes p's target, and checks that its guest runs and
// answers, and runs nowhere else. It returns the console session it
// opened on the guest (one at a time).
func (p *pair) promote(t *testing.T) *session {
	t.Helper()
	resp, err := p.dst.client.Promote(t.Context(), p.promoteReq())
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachine().GetMode() != active {
		t.Fatalf("promoted mode %v", resp.GetMachine().GetMode())
	}
	p.dst.wait(t, p.dref.Id, "the target RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	con := p.dst.console(t, p.dref)
	guestHas(t, con, "echo alive", "alive")
	if n := p.guests(); n != 1 {
		t.Fatalf("%d guests run, want 1", n)
	}
	return con
}

// settledAtTarget checks a migration that handed the guest over: the
// source's VM is gone, the target holds the guest paused until its
// Promote, and then runs it.
func (p *pair) settledAtTarget(t *testing.T) {
	t.Helper()
	p.src.wait(t, p.sref.Id, "the source TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	p.receivedAtTarget(t)
	p.promote(t)
}

func TestSIGKILLOfTheSourceVMMDuringTheSend(t *testing.T) {
	p, _ := startSlowly(t, 1<<30)
	if err := syscall.Kill(p.src.vmmPid(t, p.sref.Id), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	st := p.outcome(t)
	t.Logf("after SIGKILL: %v %q; complete-forwarded %v, complete-acked %v", st.GetPhase(), st.GetMessage(),
		p.src.marker(p.sref.Id, migration.ForwardedFile), p.src.marker(p.sref.Id, migration.AckedFile))
	// Killed before Complete: Complete never reached the target, which
	// never resumed. The guest died with its VMM.
	if st.GetPhase() != phFailed || !strings.Contains(st.GetMessage(), "signal 9") {
		t.Fatalf("migration %v, want FAILED by signal 9", st)
	}
	p.src.wait(t, p.sref.Id, "the source TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	p.dst.wait(t, p.dref.Id, "the target AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	if n := p.guests(); n != 0 {
		t.Fatalf("%d guests run", n)
	}
}

func TestSIGTERMOfTheSourceVMMDuringTheSend(t *testing.T) {
	p, endpoint := startSlowly(t, 512<<20)
	if err := syscall.Kill(p.src.vmmPid(t, p.sref.Id), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// cloud-hypervisor finishes the send before it exits: the relay's
	// markers decide, whatever the exit status and the event monitor say.
	st := p.outcome(t)
	unit, _ := p.src.cfg.Launcher.Status(t.Context(), p.sref.Id)
	events, _ := chapi.ReadEvents(filepath.Join(p.src.cfg.StateDir, "vm", p.sref.Id, eventsFile))
	t.Logf("after SIGTERM: %v %q; the VMM %v (exit %d, signal %d); migration-finished written: %v; complete-acked %v",
		st.GetPhase(), st.GetMessage(), unit.State, unit.ExitCode, unit.Signal,
		chapi.LastOf(events, 0, chapi.EventMigrationFinished) != "", p.src.marker(p.sref.Id, migration.AckedFile))
	if st.GetPhase() != phSucceeded || st.GetTargetEndpoint() != endpoint {
		t.Fatalf("migration %v, want SUCCEEDED", st)
	}
	p.settledAtTarget(t)
}

func TestRestartOfTheSourceDuringAMigration(t *testing.T) {
	p, _ := startSlowly(t, 512<<20)
	// The relay runs in a unit of its own: the restart does not cut it.
	p.src.restart(t)
	if st, err := p.src.cfg.Launcher.Status(t.Context(), launcher.RelayID(p.sref.Id)); err != nil || st.State != launcher.Running {
		t.Fatalf("the relay unit after the restart: %+v, %v", st, err)
	}
	st := p.outcome(t)
	t.Logf("after the restart: %v %q", st.GetPhase(), st.GetMessage())
	if st.GetPhase() != phSucceeded {
		t.Fatalf("migration %v, want SUCCEEDED", st)
	}
	p.settledAtTarget(t)
}

func TestRestartOfTheTargetDuringAReceive(t *testing.T) {
	p, endpoint := startSlowly(t, 512<<20)
	_, token, err := migration.ParseEndpoint(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	// A new process has a new router, with no routes.
	p.dst.cfg.Migration.Listener.Unregister(migration.HashToken(token))
	p.dst.restart(t)
	// The claim is persisted: the spent token is not routed again.
	if p.dst.cfg.Migration.Listener.Pending(migration.HashToken(token)) {
		t.Fatal("a claimed token was routed again after a restart")
	}
	if st, err := p.dst.cfg.Launcher.Status(t.Context(), launcher.RelayID(p.dref.Id)); err != nil || st.State != launcher.Running {
		t.Fatalf("the target's relay unit after the restart: %+v, %v", st, err)
	}
	st := p.outcome(t)
	t.Logf("after the target's restart: %v %q", st.GetPhase(), st.GetMessage())
	if st.GetPhase() != phSucceeded {
		t.Fatalf("migration %v, want SUCCEEDED", st)
	}
	p.settledAtTarget(t)
	if _, err := p.dst.client.Promote(t.Context(), p.promoteReq()); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareAndPromoteDuringAReceive(t *testing.T) {
	p, endpoint := startSlowly(t, 512<<20)
	// A repeated PrepareMigration never kills a receiving VMM.
	if again := p.prepare(t); again != endpoint {
		t.Fatalf("PrepareMigration during the receive: %q, want %q", again, endpoint)
	}
	// Nothing was received yet: no Promote.
	_, err := p.dst.client.Promote(t.Context(), p.promoteReq())
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Promote during the receive: %v, want FAILED_PRECONDITION", err)
	}
	st := p.outcome(t)
	if st.GetPhase() != phSucceeded {
		t.Fatalf("migration %v, want SUCCEEDED", st)
	}
	p.receivedAtTarget(t)
	if again := p.prepare(t); again != endpoint {
		t.Fatalf("PrepareMigration after the receive: %q, want %q", again, endpoint)
	}
	// The target holds this attempt's guest: another is CONFLICT.
	if _, err := p.dst.client.PrepareMigration(t.Context(), &machinev1alpha1.PrepareMigrationRequest{Ref: p.dref, AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("PrepareMigration of another attempt after the receive: %v, want CONFLICT", err)
	}
	p.receivedAtTarget(t)
	for i := range 2 {
		resp, err := p.dst.client.Promote(t.Context(), p.promoteReq())
		if err != nil || resp.GetMachine().GetMode() != active || resp.GetMachine().GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
			t.Fatalf("Promote #%d: %v, %v", i+1, resp, err)
		}
	}
}

func TestPromoteOfATargetNotReceived(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 2)
	h.create(t, r, target, spec("", guestVolume(t)))
	attempt := unique("attempt")
	promote := &machinev1alpha1.PromoteRequest{Ref: r, AttemptId: attempt}
	if _, err := h.client.Promote(ctx, &machinev1alpha1.PromoteRequest{Ref: r}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Promote without an attempt: %v, want INVALID_ARGUMENT", err)
	}
	if _, err := h.client.Promote(ctx, promote); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Promote of an unprepared target: %v, want FAILED_PRECONDITION", err)
	}
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("PrepareMigration without an attempt: %v, want INVALID_ARGUMENT", err)
	}
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: attempt}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Promote(ctx, promote); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Promote of a waiting target: %v, want FAILED_PRECONDITION", err)
	}
	if _, err := h.client.Promote(ctx, &machinev1alpha1.PromoteRequest{Ref: r, AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("Promote naming another attempt: %v, want CONFLICT", err)
	}
	// Deleted (a rollback releases the target): never promoted after.
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{r.Id, launcher.RelayID(r.Id)} {
		if st, _ := h.cfg.Launcher.Status(ctx, unit); st.State != launcher.Unknown {
			t.Fatalf("unit %s is %v after Delete", unit, st.State)
		}
	}
	if _, err := h.client.Promote(ctx, promote); eristatus.Reason(err) != eristatus.ReasonExecutionStateLost {
		t.Fatalf("Promote after Delete: %v, want EXECUTION_STATE_LOST", err)
	}
	if _, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetMachine after Promote after Delete: %v", err)
	}
}

// TestTheCompleteWindow cuts the stream right after the source relay
// forwarded Complete: the target receives the guest paused, its OK never
// comes back. The source must stay paused, and the migration RUNNING for
// the operator; the guest runs nowhere until the target's Promote, and
// never twice.
func TestTheCompleteWindow(t *testing.T) {
	p := newPair(t, counterSpec(t, 256<<20))
	p.src.srv.relayTest.DropAfterComplete = true
	p.src.console(t, p.sref).WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	p.neverTwo(t)
	p.migrate(t, p.prepare(t))
	m := p.src.wait(t, p.sref.Id, "the operator's message", func(m *machinev1alpha1.Machine) bool {
		return strings.Contains(m.GetMigration().GetMessage(), "compute.ectobase.dev/recover")
	})
	t.Logf("the source: %v %q", m.GetMigration().GetPhase(), m.GetMigration().GetMessage())
	p.receivedAtTarget(t)
	if !p.src.marker(p.sref.Id, migration.ForwardedFile) || p.src.marker(p.sref.Id, migration.AckedFile) {
		t.Fatal("the markers of an unanswered Complete")
	}
	// It stays so: the source paused, the migration RUNNING.
	time.Sleep(5 * time.Second)
	resp, err := p.src.client.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: p.sref.Id})
	if err != nil {
		t.Fatal(err)
	}
	if ph := resp.GetMachine().GetMigration().GetPhase(); ph != phRunning {
		t.Fatalf("the migration is %v, want RUNNING", ph)
	}
	if p.src.guestRuns(p.sref.Id) {
		t.Fatal("the source's guest runs again")
	}
	// A cancel changes nothing past the switchover.
	if _, err := p.src.client.CancelMigration(t.Context(), p.cancelReq()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if p.src.guestRuns(p.sref.Id) {
		t.Fatal("the source's guest runs again after a cancel")
	}
	if n := p.guests(); n != 0 {
		t.Fatalf("%d guests run, want none", n)
	}
	// The operator's resolution: the source goes; its relay goes after
	// its VMM.
	if _, err := p.src.client.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: p.sref}); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{p.sref.Id, launcher.RelayID(p.sref.Id)} {
		if st, _ := p.src.cfg.Launcher.Status(t.Context(), unit); st.State != launcher.Unknown {
			t.Fatalf("unit %s is %v after Delete", unit, st.State)
		}
	}
	// Central rolls forward: the target is promoted, and runs the guest.
	p.promote(t)
}

func TestDeleteOfAMachineWhoseRecordDoesNotLoad(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	dir := filepath.Join(h.cfg.StateDir, "vm", r.Id)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatalf("DeleteMachine of a machine whose record does not load: %v", err)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Unknown {
		t.Fatalf("its unit is %v", st.State)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("its directory: %v", err)
	}
	// The holder is tombstoned.
	if _, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: spec("")}); err == nil {
		t.Fatal("the deleted holder was created again")
	}
}

// TestAStaleReceiveWatcherRecordsNothing: a watcher of a replaced
// receiver, or one stopped while it waited for the lock, never records
// its outcome over a fresh receiver's.
func TestAStaleReceiveWatcherRecordsNothing(t *testing.T) {
	store, err := vmstate.Open(chtest.ShortDir(t, "rw-"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: Config{Launcher: &fakeUnits{}}.withDefaults(), store: store, log: slog.New(slog.DiscardHandler), locks: map[string]*machineLock{}}
	rec := &vmstate.Record{Ref: vmstate.Ref{ID: "m-1", MachineID: "m", Epoch: 2}, Mode: subject.MigrationTarget, Receive: &vmstate.Receive{Endpoint: "ch-migrate://h:1/fresh"}}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	if !s.applyReceive(t.Context(), "m-1", "ch-migrate://h:1/stale", chapi.EventMigrationReceiveFailed) {
		t.Fatal("a stale watcher goes on")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.applyReceive(ctx, "m-1", "ch-migrate://h:1/fresh", chapi.EventMigrationReceiveFailed)
	got, err := store.Load("m-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Receive.Outcome != "" {
		t.Fatalf("a stale watcher recorded %q", got.Receive.Outcome)
	}
	if !s.applyReceive(t.Context(), "m-1", "ch-migrate://h:1/fresh", chapi.EventMigrationReceiveFailed) {
		t.Fatal("the fresh watcher goes on")
	}
	if got, _ := store.Load("m-1"); got.Receive.Outcome != chapi.EventMigrationReceiveFailed {
		t.Fatalf("the fresh watcher recorded %q", got.Receive.Outcome)
	}
}

// relayPid is the pid of machine id's relay process.
func (h *host) relayPid(t *testing.T, id string) int {
	t.Helper()
	dir := filepath.Join(h.cfg.StateDir, "vm", id)
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range procs {
		cmd, err := os.ReadFile(filepath.Join(p, "cmdline"))
		if err != nil || !strings.Contains(string(cmd), relayArg+"\x00") {
			continue
		}
		if cwd, err := os.Readlink(filepath.Join(p, "cwd")); err == nil && cwd == dir {
			pid, _ := strconv.Atoi(filepath.Base(p))
			return pid
		}
	}
	t.Fatalf("no relay process of %s", id)
	return 0
}

// TestAStrandedRelayThatDies: the source VMM was frozen before Complete
// left, so the death of its stranded relay, which closes the VMM's
// connection, cannot make it resume the guest; SIGTERM does not even end
// the relay.
func TestAStrandedRelayThatDies(t *testing.T) {
	p := newPair(t, counterSpec(t, 256<<20))
	p.src.srv.relayTest.DropAfterComplete = true
	p.src.console(t, p.sref).WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	p.neverTwo(t)
	p.migrate(t, p.prepare(t))
	// Once the VMM sends (the provider asked it)...
	events := filepath.Join(p.src.cfg.StateDir, "vm", p.sref.Id, eventsFile)
	for start := time.Now(); ; {
		if ev, _ := chapi.ReadEvents(events); chapi.LastOf(ev, 0, eventMigrationStarting) != "" {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatal("the send never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// No provider runs at the source from here: the relay alone must keep
	// the VMM from resuming.
	p.src.grpc.Stop()
	p.src.srv.Close()
	dir := filepath.Join(p.src.cfg.StateDir, "vm", p.sref.Id)
	deadline := time.Now().Add(60 * time.Second)
	for {
		if st, err := migration.ReadStatus(dir); err == nil && st.Stranded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the source relay never stranded")
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.receivedAtTarget(t)
	if st, _ := p.src.cfg.Launcher.Status(t.Context(), p.sref.Id); !st.Frozen {
		t.Fatalf("the stranded source VMM is not frozen: %+v", st)
	}

	pid := p.src.relayPid(t, p.sref.Id)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		if err := syscall.Kill(pid, sig); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second)
	if st, _ := p.src.cfg.Launcher.Status(t.Context(), launcher.RelayID(p.sref.Id)); st.State != launcher.Running {
		t.Fatalf("the stranded relay ended on SIGTERM, SIGINT or SIGHUP: %+v", st)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// Long enough for an unfrozen VMM to resume (the review saw it within
	// 3 s).
	time.Sleep(6 * time.Second)
	if p.src.guestRuns(p.sref.Id) {
		t.Fatal("the source resumed the guest after its relay died")
	}
	// The provider comes back and adopts the migration.
	p.src.start(t)
	p.src.wait(t, p.sref.Id, "the operator's message", func(m *machinev1alpha1.Machine) bool {
		return strings.Contains(m.GetMigration().GetMessage(), "compute.ectobase.dev/recover")
	})
	relay, _ := p.src.cfg.Launcher.Status(t.Context(), launcher.RelayID(p.sref.Id))
	unit, _ := p.src.cfg.Launcher.Status(t.Context(), p.sref.Id)
	resp, err := p.src.client.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: p.sref.Id})
	if err != nil {
		t.Fatal(err)
	}
	mig := resp.GetMachine().GetMigration()
	t.Logf("after SIGKILL of the stranded relay: relay %+v; source VMM %+v; guests %d; migration %v %q",
		relay, unit, p.guests(), mig.GetPhase(), mig.GetMessage())
	if relay.State == launcher.Running || unit.State != launcher.Running || !unit.Frozen {
		t.Fatalf("the relay %+v, the source VMM %+v: want the relay dead and the VMM frozen", relay, unit)
	}
	if mig.GetPhase() != phRunning || !strings.Contains(mig.GetMessage(), "frozen") || !strings.Contains(mig.GetMessage(), "compute.ectobase.dev/recover") {
		t.Fatalf("migration %v", mig)
	}
	if p.src.guestRuns(p.sref.Id) || p.guests() != 0 {
		t.Fatalf("a guest runs before the Promote: %d guests", p.guests())
	}
	// The source goes (the operator's resolution); the target, promoted,
	// runs the guest.
	if _, err := p.src.client.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: p.sref}); err != nil {
		t.Fatal(err)
	}
	if st, _ := p.src.cfg.Launcher.Status(t.Context(), p.sref.Id); st.State != launcher.Unknown {
		t.Fatalf("the frozen VMM's unit after Delete: %+v", st)
	}
	p.promote(t)
}

// TestARestartReconcilesTheReceivedTarget: a restart of the target's
// daemon observes only: a received guest stays paused, and nothing but
// Promote resumes it; a received guest whose VMM ended while no daemon ran
// is recorded LOST, and its Promote is EXECUTION_STATE_LOST, never OK.
func TestARestartReconcilesTheReceivedTarget(t *testing.T) {
	p := newPair(t, spec("", guestVolume(t)))
	p.migrate(t, p.prepare(t))
	if st := p.outcome(t); st.GetPhase() != phSucceeded {
		t.Fatalf("migration %v, want SUCCEEDED", st)
	}
	p.receivedAtTarget(t)
	p.dst.restart(t)
	p.receivedAtTarget(t)

	// The VMM dies while no daemon runs.
	p.dst.grpc.Stop()
	p.dst.srv.Close()
	if err := p.dst.cfg.Launcher.Kill(t.Context(), p.dref.Id); err != nil {
		t.Fatal(err)
	}
	p.dst.start(t)
	rec, err := p.dst.srv.store.Load(p.dref.Id)
	if err != nil || rec.Receive.State != vmstate.Lost {
		t.Fatalf("the record after the restart: %+v, %v; want the receive Lost", rec.Receive, err)
	}
	m := p.dst.wait(t, p.dref.Id, "LOST", func(m *machinev1alpha1.Machine) bool {
		return m.GetReceive().GetState() == machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_LOST
	})
	if m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED || m.GetExecutionState() != machinev1alpha1.ExecutionState_EXECUTION_STATE_LOST {
		t.Fatalf("the lost target: %v", m)
	}
	for range 2 {
		if _, err := p.dst.client.Promote(t.Context(), p.promoteReq()); eristatus.Reason(err) != eristatus.ReasonExecutionStateLost {
			t.Fatalf("Promote of the lost target: %v, want EXECUTION_STATE_LOST", err)
		}
	}
}
