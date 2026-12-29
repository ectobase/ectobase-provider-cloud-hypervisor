// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// liveConn reaches h's server as it runs now: a client made on it outlives
// h.restart, as one of a computelet outlives a provider restart.
type liveConn struct{ h *host }

func (c liveConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return c.h.conn.Invoke(ctx, method, args, reply, opts...)
}

func (c liveConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.h.conn.NewStream(ctx, desc, method, opts...)
}

// unknownTarget is an endpoint of h's own listener with a token no target
// holds: a Migrate to it starts a relay, which the listener refuses.
func unknownTarget(h *host) string {
	return "ch-migrate://" + h.cfg.Migration.Advertise + "/unknown?guest=" + h.srv.guest + "&relay=" + migration.ProtocolVersion
}

// A cancellation of an attempt the machine never started is on disk, in
// the machine's record, before CancelMigration answers; it survives a
// restart of the provider, after which a delayed Migrate of the attempt is
// refused CANCELLED and starts no relay ([af] §4.22.1, spec 43).
func TestTombstoneIsDurable(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	attempt, endpoint := unique("attempt"), unknownTarget(h)

	resp, err := h.client.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: r, AttemptId: attempt, TargetEndpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	if st := resp.GetMigration(); st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED || st.GetAttemptId() != attempt {
		t.Fatalf("CancelMigration of an unknown attempt = %v, want it CANCELLED", st)
	}
	store, err := vmstate.Open(h.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.Load(r.Id)
	if err != nil {
		t.Fatal(err)
	}
	if a := rec.Attempts[attempt]; a == nil || a.Phase != phaseCancelled || a.TargetEndpoint != endpoint {
		t.Fatalf("the record holds %+v for the attempt, want its tombstone", a)
	}

	h.restart(t)
	_, err = h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: r, TargetEndpoint: endpoint, AttemptId: attempt})
	if eristatus.Reason(err) != eristatus.ReasonCancelled {
		t.Fatalf("Migrate of the cancelled attempt after a restart: %v, want CANCELLED", err)
	}
	m := h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if m.GetMigration() != nil {
		t.Fatalf("the source reports migration %v, want none", m.GetMigration())
	}
	if st, err := h.cfg.Launcher.Status(ctx, launcher.RelayID(r.Id)); err == nil && st.State == launcher.Running {
		t.Fatal("a relay runs for the cancelled attempt")
	}
	resp, err = h.client.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: r, AttemptId: attempt, TargetEndpoint: endpoint})
	if err != nil || resp.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED {
		t.Fatalf("a repeated CancelMigration after the restart: %v, %v, want CANCELLED", resp, err)
	}
}

// A Migrate and a CancelMigration of one attempt serialize on the machine's
// lock, held from the tombstone check to the relay's start: a cancel that
// arrives while Migrate is between the two waits, and then finds the
// attempt started, so it never answers a tombstone's CANCELLED for an
// attempt whose relay starts.
func TestCancelSerializesWithMigrate(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	attempt, endpoint := unique("attempt"), unknownTarget(h)

	inside := make(chan struct{})
	h.srv.migrateHook = func() {
		close(inside)
		time.Sleep(500 * time.Millisecond)
	}
	defer func() { h.srv.migrateHook = nil }()
	var (
		wg         sync.WaitGroup
		migrateErr error
	)
	wg.Go(func() {
		_, migrateErr = h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: r, TargetEndpoint: endpoint, AttemptId: attempt})
	})
	<-inside
	resp, err := h.client.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: r, AttemptId: attempt, TargetEndpoint: endpoint})
	wg.Wait()
	if err != nil || migrateErr != nil {
		t.Fatalf("CancelMigration: %v; Migrate: %v", err, migrateErr)
	}
	switch resp.GetMigration().GetPhase() {
	case machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCEL_REQUESTED, machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING,
		machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED:
	default:
		t.Fatalf("CancelMigration during Migrate's start = %v, want the started attempt's phase", resp.GetMigration())
	}
	store, err := vmstate.Open(h.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.Load(r.Id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Attempts[attempt] != nil {
		t.Fatalf("a tombstone %+v was written for an attempt that started", rec.Attempts[attempt])
	}
	if rec.Migration == nil || rec.Migration.AttemptID != attempt || !rec.Migration.CancelRequested {
		t.Fatalf("the record's migration is %+v, want the attempt, its cancel requested", rec.Migration)
	}
	m := h.wait(t, r.Id, "the attempt ended", func(m *machinev1alpha1.Machine) bool {
		ph := m.GetMigration().GetPhase()
		return ph == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED || ph == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED
	})
	if m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("the source is %v, want RUNNING", m.GetState())
	}
}

// A tombstone binds its attempt to its machine until DeleteMachine retires
// the machine: never by time.
func TestTombstoneGoesOnlyWithItsMachine(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	first, second := ref(unique("m"), unique("machine"), 1), ref(unique("m"), unique("machine"), 1)
	h.create(t, first, active, spec(""))
	h.create(t, second, active, spec(""))
	attempt, endpoint := unique("attempt"), unknownTarget(h)
	cancel := func(r *machinev1alpha1.MachineRef) error {
		_, err := h.client.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: r, AttemptId: attempt, TargetEndpoint: endpoint})
		return err
	}
	if err := cancel(first); err != nil {
		t.Fatal(err)
	}
	if err := cancel(second); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("the attempt named for another machine: %v, want CONFLICT", err)
	}
	h.restart(t)
	if err := cancel(second); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("after a restart, the attempt named for another machine: %v, want CONFLICT", err)
	}
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: first}); err != nil {
		t.Fatal(err)
	}
	if err := cancel(second); err != nil {
		t.Fatalf("the attempt once its machine is deleted: %v", err)
	}
}
