// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"strings"
	"testing"
	"time"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
)

// TestRollForward resolves a migration stuck after Complete whose target
// received the guest (migration-receive-finished): the operator rolls it
// forward on the source, which then reports SUCCEEDED, keeps its VMM
// frozen, and the target is promoted. Nothing is lost; the guest never
// runs twice.
func TestRollForward(t *testing.T) {
	p := newPair(t, counterSpec(t, 256<<20))
	p.src.srv.relayTest.DropAfterComplete = true
	p.src.exec(t, p.sref).WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	p.neverTwo(t)
	endpoint := p.prepare(t)

	// Refused before a migration was forwarded.
	if err := RollForward(p.src.cfg.StateDir, p.sref.Id); err == nil {
		t.Fatal("RollForward of a machine that does not migrate was accepted")
	}

	p.migrate(t, endpoint)
	p.src.wait(t, p.sref.Id, "the operator's message", func(m *machinev1alpha1.Machine) bool {
		return strings.Contains(m.GetMigration().GetMessage(), "compute.ectobase.dev/recover")
	})
	// The operator checked: the target received the guest and runs it.
	p.dst.wait(t, p.dref.Id, "the target RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if p.dst.srv.receiveOutcome(p.dref.Id) != "migration-receive-finished" {
		t.Fatal("the target has no migration-receive-finished")
	}
	if err := RollForward(p.src.cfg.StateDir, p.sref.Id); err != nil {
		t.Fatal(err)
	}
	m := p.src.wait(t, p.sref.Id, "SUCCEEDED", func(m *machinev1alpha1.Machine) bool {
		return m.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED
	})
	if m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED || m.GetMigration().GetTargetEndpoint() != endpoint {
		t.Fatalf("the source after the roll forward: %v", m)
	}
	if !p.src.marker(p.sref.Id, migration.AckedFile) {
		t.Fatal("no complete-acked")
	}
	// Repeated, it changes nothing.
	if err := RollForward(p.src.cfg.StateDir, p.sref.Id); err != nil {
		t.Fatalf("a repeated RollForward: %v", err)
	}
	time.Sleep(2 * time.Second)
	if p.src.guestRuns(p.sref.Id) || p.guests() != 1 {
		t.Fatalf("after the roll forward: the source runs %v, %d guests", p.src.guestRuns(p.sref.Id), p.guests())
	}
	if _, err := p.dst.client.Promote(t.Context(), &machinev1alpha1.PromoteRequest{Ref: p.dref}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.src.client.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: p.sref}); err != nil {
		t.Fatal(err)
	}
	guestHas(t, p.dst.exec(t, p.dref), "echo rolled-$((6*7))", "rolled-42")
}
