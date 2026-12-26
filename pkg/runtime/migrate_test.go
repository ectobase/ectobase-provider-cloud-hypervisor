// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// counterSpec is a machine whose boot disk, a block_path both hosts share,
// runs the guest's counter workload.
func counterSpec(t *testing.T, memory int64) *machinev1alpha1.MachineSpec {
	t.Helper()
	s := spec("#cloud-config\n# ectobase-counter\n", guestVolume(t))
	s.Resources.MemoryBytes = memory
	return s
}

// pair is a source and a target host, and a machine on the source.
type pair struct {
	src, dst   *host
	sref, dref *machinev1alpha1.MachineRef
	sspec      *machinev1alpha1.MachineSpec
	// attempt is the migration's attempt, which prepare binds the target
	// to; endpoint is the one migrate sent to.
	attempt, endpoint string
}

// newPair starts the machine of s on a new source host and creates its
// MIGRATION_TARGET on a new target host, with an interface of its own.
func newPair(t *testing.T, s *machinev1alpha1.MachineSpec) *pair {
	t.Helper()
	ca := certtest.NewCA(t)
	p := &pair{src: newHost(t, ca), dst: newHost(t, ca), sspec: s, attempt: unique("attempt")}
	mid := unique("machine")
	p.sref, p.dref = ref(unique("m"), mid, 1), ref(unique("m"), mid, 2)
	s.Interfaces = []*machinev1alpha1.Interface{tapInterface("eth0")}
	p.src.create(t, p.sref, active, s)
	p.src.wait(t, p.sref.Id, "the source RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	d := proto.CloneOf(s)
	d.Interfaces = []*machinev1alpha1.Interface{tapInterface("eth0")}
	p.dst.create(t, p.dref, target, d)
	p.dst.wait(t, p.dref.Id, "the target AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	return p
}

func (p *pair) prepare(t *testing.T) string {
	t.Helper()
	resp, err := p.dst.client.PrepareMigration(t.Context(), &machinev1alpha1.PrepareMigrationRequest{Ref: p.dref, AttemptId: p.attempt})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.GetEndpoint(), "ch-migrate://") {
		t.Fatalf("endpoint %q", resp.GetEndpoint())
	}
	return resp.GetEndpoint()
}

func (p *pair) migrate(t *testing.T, endpoint string) {
	t.Helper()
	p.endpoint = endpoint
	if err := p.src.awaitMinUptime(t.Context(), p.sref.Id); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resp, err := p.src.client.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: p.sref, TargetEndpoint: endpoint, AttemptId: p.attempt})
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED {
			t.Fatalf("Migrate: %v", resp.GetMigration())
		}
	}
}

// outcome waits for the source's migration to end.
func (p *pair) outcome(t *testing.T) *machinev1alpha1.MigrationStatus {
	t.Helper()
	m := p.src.wait(t, p.sref.Id, "a terminal migration phase", func(m *machinev1alpha1.Machine) bool {
		ph := m.GetMigration().GetPhase()
		return ph != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING && ph != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCEL_REQUESTED &&
			ph != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_UNSPECIFIED
	})
	return m.GetMigration()
}

func TestLiveMigrationCarriesTheGuest(t *testing.T) {
	p := newPair(t, counterSpec(t, 256<<20))
	con := p.src.exec(t, p.sref)
	con.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	con.Send(t, "echo carried-$((6*7)) > /marker")
	time.Sleep(3 * time.Second) // the counter writes on

	endpoint := p.prepare(t)
	if again := p.prepare(t); again != endpoint {
		t.Fatalf("a second PrepareMigration of a waiting target: %q, want %q", again, endpoint)
	}
	p.migrate(t, endpoint)
	if st := p.outcome(t); st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED || st.GetTargetEndpoint() != endpoint {
		t.Fatalf("migration %v", st)
	}
	p.src.wait(t, p.sref.Id, "the source TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	// The target holds the guest paused: it runs only after its Promote.
	p.receivedAtTarget(t)
	dcon := p.promote(t)
	// A cancel after the hand-off changes nothing.
	c, err := p.src.client.CancelMigration(t.Context(), p.cancelReq())
	if err != nil || c.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("CancelMigration after success: %v, %v", c, err)
	}

	// The guest's memory and its disk came along: the marker, and every
	// counter block written before, during and after the move.
	guestHas(t, dcon, "cat /marker", "carried-42")
	dcon.Send(t, "touch /stop")
	dcon.WaitFor(t, "ECTOBASE-COUNTER-STOPPED", 60*time.Second)
	dcon.Send(t, "/ectobase-counter verify /dev/vda")
	out := dcon.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED", 60*time.Second)
	if strings.Contains(out, "ECTOBASE-COUNTER-BAD") {
		t.Fatalf("the counter has a gap:\n%s", out)
	}
}

// slowly makes the source's relay write at most 20 MB/s to the target:
// a migration of a 1 GiB guest runs for most of a minute.
func (p *pair) slowly() { p.src.srv.relayTest.Rate = 20 << 20 }

func TestCancelBeforeTheHandOff(t *testing.T) {
	p := newPair(t, counterSpec(t, 1<<30))
	p.slowly()
	con := p.src.exec(t, p.sref)
	con.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	endpoint := p.prepare(t)
	p.migrate(t, endpoint)
	time.Sleep(2 * time.Second)
	for range 2 {
		if _, err := p.src.client.CancelMigration(t.Context(), p.cancelReq()); err != nil {
			t.Fatal(err)
		}
	}
	st := p.outcome(t)
	t.Logf("after the cancel: %v %q", st.GetPhase(), st.GetMessage())
	if st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED {
		t.Fatalf("migration %v, want CANCELLED", st)
	}
	p.src.wait(t, p.sref.Id, "the source RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	guestHas(t, con, "echo alive", "alive")
	// The target's receive failed; a new PrepareMigration starts afresh.
	p.dst.wait(t, p.dref.Id, "the target AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	deadline := time.Now().Add(10 * time.Second)
	for {
		again := p.prepare(t)
		if again != endpoint {
			break
		}
		// The receive's failure is recorded a poll late.
		if time.Now().After(deadline) {
			t.Fatal("PrepareMigration after a failed receive returned the spent endpoint")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestMigrateRefusals(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	stopped := spec("", vhostVolume("root", "/nonexistent/vhost.sock", 0))
	stopped.Power = machinev1alpha1.Power_POWER_OFF
	h.create(t, r, active, stopped)
	_, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: r, TargetEndpoint: "ch-migrate://127.0.0.1:1/x", AttemptId: unique("attempt")})
	if eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), "vhost-user-blk") {
		t.Errorf("Migrate of a machine with a vhost-user-blk volume: %v, want UNSUPPORTED", err)
	}
	plain := ref(unique("m"), unique("machine"), 1)
	h.create(t, plain, active, spec(""))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: plain, TargetEndpoint: "fake://x", AttemptId: unique("attempt")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("Migrate to a foreign endpoint: %v, want InvalidArgument", err)
	}
	tgt := ref(unique("m"), unique("machine"), 2)
	h.create(t, tgt, target, spec(""))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: tgt, TargetEndpoint: "ch-migrate://127.0.0.1:1/x", AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonModeConflict {
		t.Errorf("Migrate of a target: %v, want MODE_CONFLICT", err)
	}
	// A machine that is powered off, or whose VMM ended, moves offline only:
	// UNSUPPORTED, which the computelet takes as this attempt's definitive
	// answer (computelet.Classify), not as a transient one to retry.
	off := ref(unique("m"), unique("machine"), 1)
	offSpec := spec("")
	offSpec.Power = machinev1alpha1.Power_POWER_OFF
	h.create(t, off, active, offSpec)
	h.wait(t, off.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: off, TargetEndpoint: "ch-migrate://127.0.0.1:1/x", AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), "not running") {
		t.Errorf("Migrate of a stopped machine: %v, want UNSUPPORTED", err)
	}
	dead := ref(unique("m"), unique("machine"), 1)
	h.create(t, dead, active, spec(""))
	h.wait(t, dead.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if err := h.cfg.Launcher.Kill(ctx, dead.Id); err != nil {
		t.Fatal(err)
	}
	h.wait(t, dead.Id, "TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: dead, TargetEndpoint: "ch-migrate://127.0.0.1:1/x", AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), "not running") {
		t.Errorf("Migrate of a machine whose VMM is gone: %v, want UNSUPPORTED", err)
	}

	// A target that refuses the token: the migration FAILED, the source
	// runs on.
	h.wait(t, plain.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if err := h.awaitMinUptime(ctx, plain.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: plain, TargetEndpoint: "ch-migrate://" + h.cfg.Migration.Advertise + "/unknown", AttemptId: unique("attempt")}); err != nil {
		t.Fatal(err)
	}
	m := h.wait(t, plain.Id, "a terminal phase", func(m *machinev1alpha1.Machine) bool {
		return m.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED
	})
	if !strings.Contains(m.GetMigration().GetMessage(), "unknown token") || m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("after a refused token: %v", m)
	}
}

// fakeUnits is a launcher whose units have set statuses, by id.
type fakeUnits struct {
	mu     sync.Mutex
	st     map[string]launcher.Status
	killed []string
	frozen []string
	thawed []string
}

func (f *fakeUnits) Start(context.Context, string, launcher.Spec) error { return nil }
func (f *fakeUnits) Stop(context.Context, string) error                 { return nil }
func (f *fakeUnits) Kill(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, id)
	return nil
}
func (f *fakeUnits) Status(_ context.Context, id string) (launcher.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st[id], nil
}
func (f *fakeUnits) List(context.Context) ([]launcher.Unit, error) { return nil, nil }
func (f *fakeUnits) Freeze(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frozen = append(f.frozen, id)
	return nil
}
func (f *fakeUnits) Ref(id string) launcher.UnitRef { return launcher.UnitRef{Unit: id} }
func (f *fakeUnits) Thaw(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.thawed = append(f.thawed, id)
	return nil
}

// fakeVMM answers vm.info and vm.cancel-migration on a machine's API
// socket, and counts the cancels.
type fakeVMM struct {
	cancel   int    // vm.cancel-migration's status: 204, or 409 without a migration
	state    string // vm.info's state; "" answers 404
	cancels  *atomic.Int32
	firmware string // vm.info's payload firmware, when not ""
}

func (f *fakeVMM) serve(t *testing.T, dir string) {
	t.Helper()
	f.cancels = new(atomic.Int32)
	ln, err := net.Listen("unix", filepath.Join(dir, apiSocket))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v1/vm.cancel-migration", func(w http.ResponseWriter, _ *http.Request) {
		f.cancels.Add(1)
		if f.cancel == http.StatusConflict {
			http.Error(w, `["There is no ongoing migration"]`, http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/vm.info", func(w http.ResponseWriter, _ *http.Request) {
		if f.state == "" {
			http.Error(w, `["VM is not created"]`, http.StatusNotFound)
			return
		}
		payload := "{}"
		if f.firmware != "" {
			payload = fmt.Sprintf(`{"payload":{"firmware":%q}}`, f.firmware)
		}
		_, _ = fmt.Fprintf(w, `{"config":%s,"state":%q}`, payload, f.state)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// writeEvents writes an event monitor file as the VMM does.
func writeEvents(t *testing.T, path string, events ...string) {
	t.Helper()
	var b strings.Builder
	for _, e := range events {
		fmt.Fprintf(&b, "{\n  \"timestamp\": {\"secs\": 1, \"nanos\": 2},\n  \"source\": \"vm\",\n  \"event\": %q,\n  \"properties\": null\n}\n\n", e)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSendOutcome checks how the source decides a migration's outcome,
// also after a restart: SUCCEEDED on positive evidence only (the relay's
// complete-acked or the VMM's migration-finished), never from the VMM's
// exit; FAILED or CANCELLED only once Complete can no longer have reached
// the target (the relay ended without complete-forwarded); and a
// migration whose Complete was forwarded without an answer stays RUNNING
// for the operator, whatever the VMM did since.
func TestSendOutcome(t *testing.T) {
	exited := func(code, sig int) launcher.Status {
		return launcher.Status{State: launcher.Exited, ExitCode: code, Signal: sig}
	}
	running := launcher.Status{State: launcher.Running}
	gone := launcher.Status{}
	const (
		starting  = "migration-starting"
		finished  = chapi.EventMigrationFinished
		failed    = chapi.EventMigrationFailed
		cancelled = chapi.EventMigrationCancelled
	)
	type markers struct{ forwarded, acked, delivered bool }
	frozen := launcher.Status{State: launcher.Running, Frozen: true}
	for _, tt := range []struct {
		name string
		// events are after the one event before the send.
		events      []string
		markers     markers
		relay, unit launcher.Status
		vmm         fakeVMM
		// status is the relay's RelayStatus, if any.
		status          *migration.RelayStatus
		cancelRequested bool
		want            machinev1alpha1.MigrationPhase
		wantMessage     string // a part of the message
		wantCancel      bool   // the VMM was asked to cancel
		// forwardedAge is how long ago complete-forwarded was written.
		forwardedAge time.Duration
		// wantFreeze, wantThaw: the source VMM was frozen, thawed.
		wantFreeze, wantThaw bool
	}{
		// Positive evidence of the hand-over.
		{name: "finished", events: []string{starting, finished}, relay: exited(0, 0), unit: running, want: phSucceeded},
		{name: "finished, the VMM exited", events: []string{starting, finished}, relay: exited(0, 0), unit: exited(0, 0), want: phSucceeded},
		{name: "finished, after a cancel", events: []string{starting, finished}, relay: exited(0, 0), unit: exited(0, 0), cancelRequested: true, want: phSucceeded},
		{name: "acked, no event, the VMM exited 0", events: []string{starting}, markers: markers{true, true, false}, relay: exited(0, 0), unit: exited(0, 0), want: phSucceeded},
		{name: "acked, no event, the VMM SIGTERMed and exited 1", events: []string{starting}, markers: markers{true, true, false}, relay: exited(0, 0), unit: exited(1, 0), want: phSucceeded},
		{name: "acked, no event, the VMM died by SIGSYS", events: []string{starting}, markers: markers{true, true, false}, relay: running, unit: exited(0, 31), want: phSucceeded},
		{name: "acked, the unit is gone", markers: markers{true, true, false}, relay: gone, unit: gone, want: phSucceeded},
		// Complete forwarded, no answer: the target may run the guest.
		{name: "forwarded, the answer on its way", events: []string{starting}, markers: markers{true, false, false}, relay: running, unit: running, want: phRunning, wantFreeze: true},
		{name: "forwarded without an ack, the relay stranded", events: []string{starting}, markers: markers{true, false, false}, relay: running, unit: running, status: &migration.RelayStatus{Message: "lost", Stranded: true},
			vmm: fakeVMM{cancel: 204, state: "Paused"}, want: phRunning, wantFreeze: true, wantMessage: "compute.ectobase.dev/recover"},
		{name: "forwarded without an ack, the relay gone, CH resumed and failed", events: []string{starting, failed}, markers: markers{true, false, false}, relay: exited(0, 9), unit: running,
			vmm: fakeVMM{cancel: 409, state: "Running"}, want: phRunning, wantFreeze: true, wantMessage: "compute.ectobase.dev/recover"},
		{name: "forwarded without an ack, the VMM exited 1", events: []string{starting}, markers: markers{true, false, false}, relay: exited(1, 0), unit: exited(1, 0), want: phRunning, wantMessage: "by itself"},
		{name: "forwarded without an ack, after a cancel", events: []string{starting, cancelled}, markers: markers{true, false, false}, relay: gone, unit: running,
			vmm: fakeVMM{cancel: 409, state: "Running"}, cancelRequested: true, want: phRunning, wantFreeze: true, wantMessage: "compute.ectobase.dev/recover"},
		// Not forwarded, but the relay may still forward Complete.
		{name: "a send in progress", events: []string{starting}, relay: running, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, want: phRunning},
		{name: "a send in progress after a cancel", events: []string{starting}, relay: running, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, cancelRequested: true, want: phRunning},
		{name: "failed, the relay still running", events: []string{starting, failed}, relay: running, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phRunning},
		{name: "the VMM killed during the send, the relay still running", events: []string{starting}, relay: running, unit: exited(0, 9), want: phRunning},
		// Not forwarded, and the relay is done: Complete never reached the
		// target, which resumes only on Complete.
		{name: "the VMM killed during the send", events: []string{starting}, relay: exited(1, 0), unit: exited(0, 9), want: phFailed, wantMessage: "signal 9"},
		{name: "the VMM exited with an error", events: []string{starting}, relay: exited(1, 0), unit: exited(1, 0), want: phFailed, wantMessage: "exit status 1"},
		{name: "the VMM exited 0 without a hand-over", events: []string{starting}, relay: exited(1, 0), unit: exited(0, 0), want: phFailed},
		{name: "the unit is gone", events: []string{starting}, relay: gone, unit: gone, want: phFailed, wantMessage: "unit is gone"},
		{name: "the relay ended, the VMM still winding the send up", events: []string{starting}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 204, state: "Paused"}, want: phRunning, wantCancel: true},
		{name: "failed, the guest runs", events: []string{starting, failed}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phFailed, wantCancel: true},
		{name: "failed after a cancel, the guest runs", events: []string{starting, failed}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, cancelRequested: true, want: phCancelled, wantCancel: true},
		{name: "cancelled, the guest runs", events: []string{starting, cancelled}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, cancelRequested: true, want: phCancelled, wantCancel: true},
		{name: "the relay was refused", events: []string{starting, failed}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Running"},
			status: &migration.RelayStatus{Message: "migration relay h:1: refused: unknown token"}, want: phFailed, wantCancel: true, wantMessage: "unknown token"},
		{name: "the send never started", relay: gone, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phFailed, wantCancel: true},
		{name: "the send never started, a cancel requested", relay: gone, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, cancelRequested: true, want: phCancelled, wantCancel: true},
		{name: "failed, the guest still paused", events: []string{starting, failed}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Paused"}, want: phRunning, wantCancel: true},
		// I1: a VM handed over (Created) or gone (404) is never FAILED.
		{name: "probe, 409, Created", events: []string{starting}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Created"}, want: phRunning, wantCancel: true, wantMessage: "by itself"},
		{name: "probe, 409, no VM", events: []string{starting}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409}, want: phRunning, wantCancel: true, wantMessage: "by itself"},
		// The freeze (spec §9.17): a VMM whose Complete went out stays frozen
		// until the OK is in its connection.
		{name: "acked and delivered, the relay gone before it thawed", events: []string{starting}, markers: markers{true, true, true}, relay: gone, unit: frozen, want: phSucceeded, wantThaw: true},
		{name: "acked, not delivered, the relay gone", events: []string{starting}, markers: markers{true, true, false}, relay: gone, unit: frozen, want: phSucceeded},
		{name: "forwarded without an ack, the VMM frozen", events: []string{starting, "paused"}, markers: markers{true, false, false}, relay: exited(0, 9), unit: frozen, want: phRunning, wantMessage: "frozen"},
		{name: "forwarded without an ack, the relay gone, the VMM thawed and paused", events: []string{starting, "paused"}, markers: markers{true, false, false}, relay: gone, unit: running, want: phRunning, wantMessage: "frozen", wantFreeze: true},
		{name: "forwarded without an ack, the relay gone, the source resumed", events: []string{starting, "paused", "resumed"}, markers: markers{true, false, false}, relay: gone, unit: running, want: phRunning, wantMessage: "the source resumed the guest", wantFreeze: true},
		{name: "forwarded without an ack, the source VMM gone", events: []string{starting, "paused"}, markers: markers{true, false, false}, relay: gone, unit: exited(0, 9), want: phRunning, wantMessage: "the source VMM is gone"},
		{name: "forwarded a while ago, the relay still waiting", events: []string{starting, "paused"}, markers: markers{true, false, false}, relay: running, unit: frozen, forwardedAge: 2 * time.Minute, want: phRunning, wantMessage: "compute.ectobase.dev/recover"},
		{name: "frozen, not forwarded, the relay gone", events: []string{starting, "paused", failed, "resuming", "resumed"}, relay: gone, unit: frozen, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phFailed, wantThaw: true, wantCancel: true},
		{name: "frozen, not forwarded, the relay gone, the send's end not written yet", events: []string{starting, "pausing", "paused"}, relay: gone, unit: frozen, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phRunning, wantThaw: true, wantCancel: true},
		{name: "failed in its pause, the guest stands still", events: []string{starting, "pausing", failed}, relay: exited(1, 0), unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phFailed, wantCancel: true, wantMessage: "stands still"},
		// M2: powered off before the send started.
		{name: "Created, the send never started", relay: gone, unit: running, vmm: fakeVMM{cancel: 409, state: "Created"}, want: phFailed, wantCancel: true},
		{name: "no VM, the send never started", relay: gone, unit: running, vmm: fakeVMM{cancel: 409}, want: phFailed, wantCancel: true},
		{name: "an outcome before the send does not count", relay: running, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, want: phRunning},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, err := vmstate.Open(chtest.ShortDir(t, "so-"))
			if err != nil {
				t.Fatal(err)
			}
			id := "m-1"
			units := &fakeUnits{st: map[string]launcher.Status{id: tt.unit, launcher.RelayID(id): tt.relay}}
			s := &Server{cfg: Config{Launcher: units}.withDefaults(), store: store, log: slog.New(slog.DiscardHandler), clocks: map[string]time.Time{}}
			dir := store.Dir(id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			vmm := tt.vmm
			vmm.serve(t, dir)
			// The event before the send is an outcome of an earlier one.
			writeEvents(t, filepath.Join(dir, eventsFile), append([]string{finished}, tt.events...)...)
			for name, set := range map[string]bool{migration.ForwardedFile: tt.markers.forwarded, migration.AckedFile: tt.markers.acked, migration.DeliveredFile: tt.markers.delivered} {
				if set {
					if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
						t.Fatal(err)
					}
					at := time.Now().Add(-tt.forwardedAge)
					if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tt.status != nil {
				data, _ := json.Marshal(tt.status)
				if err := os.WriteFile(filepath.Join(dir, migration.StatusFile), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m := &vmstate.Migration{Phase: phaseRunning, TargetEndpoint: "ch-migrate://h:1/t", EventsFrom: 1, CancelRequested: tt.cancelRequested}
			o := s.sendOutcome(t.Context(), id, m)
			got := machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING
			if o.phase != "" {
				got = machinev1alpha1.MigrationPhase(machinev1alpha1.MigrationPhase_value[o.final(tt.cancelRequested)])
			}
			if got != tt.want {
				t.Errorf("outcome %v (%q), want %v", got, o.message, tt.want)
			}
			if !strings.Contains(o.message, tt.wantMessage) {
				t.Errorf("message %q, want it to contain %q", o.message, tt.wantMessage)
			}
			if froze := len(units.frozen) > 0; froze != tt.wantFreeze {
				t.Errorf("the VMM was frozen: %v, want %v", froze, tt.wantFreeze)
			}
			if thawed := len(units.thawed) > 0; thawed != tt.wantThaw {
				t.Errorf("the VMM was thawed: %v, want %v", thawed, tt.wantThaw)
			}
			if asked := vmm.cancels.Load() > 0; asked != tt.wantCancel {
				t.Errorf("the VMM was asked to cancel: %v, want %v", asked, tt.wantCancel)
			}
		})
	}
}

const (
	phRunning   = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING
	phSucceeded = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED
	phFailed    = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED
	phCancelled = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED
)

// cancelReq is the CancelMigration of the attempt migrate started.
func (p *pair) cancelReq() *machinev1alpha1.CancelMigrationRequest {
	return &machinev1alpha1.CancelMigrationRequest{Ref: p.sref, AttemptId: p.attempt, TargetEndpoint: p.endpoint}
}

// promoteReq is the Promote of p's target, naming its attempt.
func (p *pair) promoteReq() *machinev1alpha1.PromoteRequest {
	return &machinev1alpha1.PromoteRequest{Ref: p.dref, AttemptId: p.attempt}
}
