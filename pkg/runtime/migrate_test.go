// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
}

// newPair starts the machine of s on a new source host and creates its
// MIGRATION_TARGET on a new target host, with an interface of its own.
func newPair(t *testing.T, s *machinev1alpha1.MachineSpec) *pair {
	t.Helper()
	ca := certtest.NewCA(t)
	p := &pair{src: newHost(t, ca), dst: newHost(t, ca), sspec: s}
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
	resp, err := p.dst.client.PrepareMigration(t.Context(), &machinev1alpha1.PrepareMigrationRequest{Ref: p.dref})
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
	for range 2 {
		resp, err := p.src.client.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: p.sref, TargetEndpoint: endpoint})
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
		return ph != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING && ph != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_UNSPECIFIED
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
	p.dst.wait(t, p.dref.Id, "the target RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	resp, err := p.dst.client.Promote(t.Context(), &machinev1alpha1.PromoteRequest{Ref: p.dref})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachine().GetMode() != active {
		t.Fatalf("promoted mode %v", resp.GetMachine().GetMode())
	}
	// A cancel after the hand-off changes nothing.
	c, err := p.src.client.CancelMigration(t.Context(), &machinev1alpha1.CancelMigrationRequest{Ref: p.sref})
	if err != nil || c.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("CancelMigration after success: %v, %v", c, err)
	}

	// The guest's memory and its disk came along: the marker, and every
	// counter block written before, during and after the move.
	dcon := p.dst.exec(t, p.dref)
	guestHas(t, dcon, "cat /marker", "carried-42")
	dcon.Send(t, "touch /stop")
	dcon.WaitFor(t, "ECTOBASE-COUNTER-STOPPED", 60*time.Second)
	dcon.Send(t, "/ectobase-counter verify /dev/vda")
	out := dcon.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED", 60*time.Second)
	if strings.Contains(out, "ECTOBASE-COUNTER-BAD") {
		t.Fatalf("the counter has a gap:\n%s", out)
	}
}

// slowConn writes at most rate bytes per second.
type slowConn struct {
	net.Conn
	rate int
}

func (c slowConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	time.Sleep(time.Duration(n) * time.Second / time.Duration(c.rate))
	return n, err
}

func TestCancelBeforeTheHandOff(t *testing.T) {
	p := newPair(t, counterSpec(t, 1<<30))
	// 1 GiB at 20 MB/s: the migration runs for most of a minute.
	p.src.srv.relayHook = func(c net.Conn) net.Conn { return slowConn{c, 20 << 20} }
	con := p.src.exec(t, p.sref)
	con.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	endpoint := p.prepare(t)
	p.migrate(t, endpoint)
	time.Sleep(2 * time.Second)
	for range 2 {
		if _, err := p.src.client.CancelMigration(t.Context(), &machinev1alpha1.CancelMigrationRequest{Ref: p.sref}); err != nil {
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
	time.Sleep(time.Second)
	if again := p.prepare(t); again == endpoint {
		t.Fatal("PrepareMigration after a failed receive returned the spent endpoint")
	}
}

func TestRestartOfTheSourceDuringAMigration(t *testing.T) {
	p := newPair(t, counterSpec(t, 1<<30))
	p.src.srv.relayHook = func(c net.Conn) net.Conn { return slowConn{c, 20 << 20} }
	p.src.exec(t, p.sref).WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	p.migrate(t, p.prepare(t))
	time.Sleep(2 * time.Second)
	// The relay dies with the old server; the VMM fails the send and runs
	// on, and the new server reads that from it.
	p.src.restart(t)
	st := p.outcome(t)
	t.Logf("after the restart: %v %q", st.GetPhase(), st.GetMessage())
	if st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED {
		t.Fatalf("migration %v, want FAILED", st)
	}
	p.src.wait(t, p.sref.Id, "the source RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	// The guest ran on at the source throughout.
	guestHas(t, p.src.exec(t, p.sref), "echo alive", "alive")
}

func TestMigrateRefusals(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", emptyDisk("scratch", 1<<20)))
	_, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: r, TargetEndpoint: "ch-migrate://127.0.0.1:1/x"})
	if eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), "EmptyDisk") {
		t.Errorf("Migrate of a machine with an EmptyDisk: %v, want UNSUPPORTED", err)
	}
	plain := ref(unique("m"), unique("machine"), 1)
	h.create(t, plain, active, spec(""))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: plain, TargetEndpoint: "fake://x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("Migrate to a foreign endpoint: %v, want InvalidArgument", err)
	}
	tgt := ref(unique("m"), unique("machine"), 2)
	h.create(t, tgt, target, spec(""))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: tgt, TargetEndpoint: "ch-migrate://127.0.0.1:1/x"}); eristatus.Reason(err) != eristatus.ReasonModeConflict {
		t.Errorf("Migrate of a target: %v, want MODE_CONFLICT", err)
	}
	// A target that refuses the token: the migration FAILED, the source
	// runs on.
	h.wait(t, plain.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: plain, TargetEndpoint: "ch-migrate://" + h.cfg.Migration.Advertise + "/unknown"}); err != nil {
		t.Fatal(err)
	}
	m := h.wait(t, plain.Id, "a terminal phase", func(m *machinev1alpha1.Machine) bool {
		return m.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED
	})
	if !strings.Contains(m.GetMigration().GetMessage(), "unknown token") || m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("after a refused token: %v", m)
	}
}

// fakeUnits is a launcher whose units have a set status.
type fakeUnits struct{ st launcher.Status }

func (f *fakeUnits) Start(context.Context, string, launcher.Spec) error { return nil }
func (f *fakeUnits) Stop(context.Context, string) error                 { return nil }
func (f *fakeUnits) Kill(context.Context, string) error                 { return nil }
func (f *fakeUnits) Status(context.Context, string) (launcher.Status, error) {
	return f.st, nil
}
func (f *fakeUnits) List(context.Context) ([]string, error) { return nil, nil }

// fakeVMM answers vm.info and vm.cancel-migration on a machine's API
// socket, and counts the cancels.
type fakeVMM struct {
	cancel  int    // vm.cancel-migration's status: 204, or 409 without a migration
	state   string // vm.info's state; "" answers 404
	cancels *atomic.Int32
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
		_, _ = fmt.Fprintf(w, `{"config":{},"state":%q}`, f.state)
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

// TestSendOutcome checks how the source decides a migration's outcome
// from its VMM, also after a restart: SUCCEEDED from the VMM's word only,
// CANCELLED only while the VMM runs the guest, and a running migration
// left alone while the VMM still migrates.
func TestSendOutcome(t *testing.T) {
	exited := func(code, sig int) launcher.Status {
		return launcher.Status{State: launcher.Exited, ExitCode: code, Signal: sig}
	}
	running := launcher.Status{State: launcher.Running}
	const (
		starting  = "migration-starting"
		finished  = chapi.EventMigrationFinished
		failed    = chapi.EventMigrationFailed
		cancelled = chapi.EventMigrationCancelled
	)
	for _, tt := range []struct {
		name string
		// events are after the one event before the send.
		events          []string
		unit            launcher.Status
		vmm             fakeVMM
		cancelRequested bool
		probe           bool
		want            machinev1alpha1.MigrationPhase
		wantCancel      bool // the VMM was asked to cancel
	}{
		{name: "finished", events: []string{starting, finished}, unit: running, want: phSucceeded},
		{name: "finished, the VMM exited", events: []string{starting, finished}, unit: exited(0, 0), want: phSucceeded},
		{name: "finished, after a cancel", events: []string{starting, finished}, unit: exited(0, 0), cancelRequested: true, want: phSucceeded},
		{name: "the VMM exited cleanly after starting, its event not written", events: []string{starting}, unit: exited(0, 0), want: phSucceeded},
		{name: "the VMM killed during the send", events: []string{starting}, unit: exited(0, 9), want: phFailed},
		{name: "the VMM exited with an error", events: []string{starting}, unit: exited(1, 0), want: phFailed},
		{name: "the VMM exited before the send started", unit: exited(0, 0), want: phFailed},
		{name: "the unit is gone", events: []string{starting}, unit: launcher.Status{}, want: phFailed},
		{name: "a send in progress", events: []string{starting}, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, want: phRunning},
		{name: "a send in progress after a cancel", events: []string{starting}, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, cancelRequested: true, want: phRunning},
		{name: "failed, the guest runs", events: []string{starting, failed}, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, want: phFailed, wantCancel: true},
		{name: "failed after a cancel, the guest runs", events: []string{starting, failed}, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, cancelRequested: true, want: phCancelled, wantCancel: true},
		{name: "cancelled, the guest runs", events: []string{starting, cancelled}, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, cancelRequested: true, want: phCancelled, wantCancel: true},
		{name: "cancelled, the VMM still winding the migration up", events: []string{starting, cancelled}, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, cancelRequested: true, want: phRunning, wantCancel: true},
		{name: "cancelled, the guest paused", events: []string{starting, cancelled}, unit: running, vmm: fakeVMM{cancel: 409, state: "Paused"}, cancelRequested: true, want: phFailed, wantCancel: true},
		{name: "cancelled, the VMM exited after", events: []string{starting, cancelled}, unit: exited(0, 0), cancelRequested: true, want: phFailed},
		{name: "failed, the VM gone, the VMM exiting", events: []string{starting, failed}, unit: running, vmm: fakeVMM{cancel: 409}, want: phRunning, wantCancel: true},
		{name: "restart: a send in progress is cancelled, its relay gone", events: []string{starting}, unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, probe: true, want: phRunning, wantCancel: true},
		{name: "restart: the send never started", unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, probe: true, want: phFailed, wantCancel: true},
		{name: "restart: the send never started, a cancel requested", unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, probe: true, cancelRequested: true, want: phCancelled, wantCancel: true},
		{name: "restart: finished", events: []string{starting, finished}, unit: exited(0, 0), probe: true, want: phSucceeded},
		{name: "restart: the VMM cancelled for the lost relay", events: []string{starting, cancelled}, unit: running, vmm: fakeVMM{cancel: 409, state: "Running"}, probe: true, want: phFailed, wantCancel: true},
		{name: "an outcome before the send does not count", unit: running, vmm: fakeVMM{cancel: 204, state: "Running"}, want: phRunning},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, err := vmstate.Open(chtest.ShortDir(t, "so-"))
			if err != nil {
				t.Fatal(err)
			}
			units := &fakeUnits{st: tt.unit}
			s := &Server{cfg: Config{Launcher: units}.withDefaults(), store: store, log: slog.New(slog.DiscardHandler)}
			id := "m-1"
			dir := store.Dir(id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			vmm := tt.vmm
			vmm.serve(t, dir)
			// The event before the send is an outcome of an earlier one.
			writeEvents(t, filepath.Join(dir, eventsFile), append([]string{finished}, tt.events...)...)
			m := &vmstate.Migration{Phase: phaseRunning, TargetEndpoint: "ch-migrate://h:1/t", EventsFrom: 1, CancelRequested: tt.cancelRequested}
			phase, msg := s.sendOutcome(t.Context(), id, m, tt.probe)
			got := machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING
			if phase != "" {
				got = machinev1alpha1.MigrationPhase(machinev1alpha1.MigrationPhase_value[phase])
			}
			if got != tt.want {
				t.Errorf("outcome %v (%q), want %v", got, msg, tt.want)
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
