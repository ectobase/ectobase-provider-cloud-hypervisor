// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
)

// computeletLike drives one machine the way core's computelet does
// (pkg/computelet/instance.go, realize): every resync it repeats
// CreateMachine with the instance's spec, its volumes staged, or, once the
// machine migrated away (its migration SUCCEEDED; computelet.MigratedAway),
// with the native connections the source no longer stages. Then it corrects
// the power, unless the machine is a migration target or its migration
// holds it (computelet.MigrationHolds: RUNNING or SUCCEEDED).
type computeletLike struct {
	h    *host
	ref  *machinev1alpha1.MachineRef
	mode corev1alpha1.GrantMode
	// staged is the spec as the computelet sends it with its volumes staged.
	staged *machinev1alpha1.MachineSpec
	// away is sticky: a machine that migrated away stays away.
	away bool
	// last is what the last resync observed.
	last *machinev1alpha1.Machine
}

// nativeVolumes are vols as an unstaged source sends them: each a native
// connection, as the volume grant's Publish returned it.
func nativeVolumes(vols []*machinev1alpha1.Volume) []*machinev1alpha1.Volume {
	out := make([]*machinev1alpha1.Volume, 0, len(vols))
	for _, v := range vols {
		v = proto.CloneOf(v)
		v.Device = &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_Connection{Connection: &corev1alpha1.VolumeConnection{
			Driver: "ceph-rbd", Attributes: map[string]string{"pool": "rbd", "image": v.GetName()}, Credential: []byte("secret"),
		}}}
		out = append(out, v)
	}
	return out
}

// resync is one reconcile of the machine; any error fails the test.
func (d *computeletLike) resync(t *testing.T) *machinev1alpha1.Machine {
	t.Helper()
	ctx := t.Context()
	if !d.away {
		// The computelet reads the machine before it stages (migratedAway).
		if got, err := d.h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: d.ref.Id}); err == nil &&
			got.GetMachine().GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
			d.away = true
		}
	}
	s := proto.CloneOf(d.staged)
	if d.away {
		s.Volumes = nativeVolumes(s.Volumes)
	}
	resp, err := d.h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: d.ref, Mode: d.mode, Spec: s})
	if err != nil {
		t.Fatalf("resync of %s (mode %v, migrated away %v): CreateMachine: %v", d.ref.Id, d.mode, d.away, err)
	}
	m := resp.GetMachine()
	switch m.GetMigration().GetPhase() {
	case machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING, machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED:
		// Held by its migration.
	default:
		if d.mode != target && !d.away && m.GetPower() != d.staged.GetPower() {
			up, err := d.h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: d.ref, Power: d.staged.GetPower()})
			if err != nil {
				t.Fatalf("resync of %s: UpdatePower: %v", d.ref.Id, err)
			}
			m = up.GetMachine()
		}
	}
	d.last = m
	return m
}

// resyncAll resyncs every driver once.
func resyncAll(t *testing.T, ds ...*computeletLike) {
	t.Helper()
	for _, d := range ds {
		d.resync(t)
	}
}

// resyncUntil resyncs every driver until cond holds, for up to 60 s.
func resyncUntil(t *testing.T, what string, cond func() bool, ds ...*computeletLike) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		resyncAll(t, ds...)
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("resynced until %s; never came", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestComputeletLikeResyncsAcrossALiveMigration repeats CreateMachine on both
// hosts, as the computelet's resync does, before, during and after a live
// migration: after SUCCEEDED the source's Create carries native
// connections, which a repeated Create ignores (ERI spec §7.6).
func TestComputeletLikeResyncsAcrossALiveMigration(t *testing.T) {
	ca := certtest.NewCA(t)
	src, dst := newHost(t, ca), newHost(t, ca)
	mid := unique("machine")
	sspec := spec("", guestVolume(t))
	sspec.Interfaces = []*machinev1alpha1.Interface{tapInterface("eth0")}
	dspec := proto.CloneOf(sspec)
	dspec.Interfaces = []*machinev1alpha1.Interface{tapInterface("eth0")}
	// Each execution attempt has a grant of its own, so another attachment.
	sspec.Interfaces[0].AttachmentId, dspec.Interfaces[0].AttachmentId = "nic-source", "nic-target"
	s := &computeletLike{h: src, ref: ref(unique("m"), mid, 1), mode: active, staged: sspec}
	d := &computeletLike{h: dst, ref: ref(unique("m"), mid, 2), mode: target, staged: dspec}
	for _, p := range []*computeletLike{s, d} {
		t.Cleanup(func() {
			_, _ = p.h.client.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: p.ref})
		})
	}
	running := func(p *computeletLike) bool {
		return p.last.GetState() == machinev1alpha1.MachineState_MACHINE_STATE_RUNNING
	}
	resyncUntil(t, "the source RUNNING", func() bool { return running(s) }, s, d)

	attempt := unique("attempt")
	resp, err := dst.client.PrepareMigration(t.Context(), &machinev1alpha1.PrepareMigrationRequest{Ref: d.ref, AttemptId: attempt})
	if err != nil {
		t.Fatal(err)
	}
	resyncAll(t, s, d)
	if err := src.awaitMinUptime(t.Context(), s.ref.Id); err != nil {
		t.Fatal(err)
	}
	// Slowed, so resyncs come while it runs.
	src.srv.relayTest.Rate = 20 << 20
	if _, err := src.client.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: s.ref, TargetEndpoint: resp.GetEndpoint(), AttemptId: attempt}); err != nil {
		t.Fatal(err)
	}
	during := 0
	resyncUntil(t, "the migration SUCCEEDED", func() bool {
		if s.last.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING {
			during++
		}
		return s.last.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED
	}, s, d)
	if during < 2 {
		t.Fatalf("only %d resyncs while the migration ran", during)
	}
	// After SUCCEEDED: the source sends native connections now. The
	// target holds the guest paused until its Promote.
	paused := func(p *computeletLike) bool {
		return p.last.GetState() == machinev1alpha1.MachineState_MACHINE_STATE_PAUSED
	}
	resyncUntil(t, "the source migrated away and the target PAUSED", func() bool { return s.away && paused(d) }, s, d)
	resyncAll(t, s, d)
	if got := s.last.GetState(); got != machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED {
		t.Fatalf("the source after SUCCEEDED: %v", got)
	}
	if _, err := dst.client.Promote(t.Context(), &machinev1alpha1.PromoteRequest{Ref: d.ref, AttemptId: attempt}); err != nil {
		t.Fatal(err)
	}
	// The target's instance keeps its role a while after Promote, then
	// becomes ACTIVE.
	resyncAll(t, s, d)
	d.mode = active
	resyncAll(t, s, d)
	if d.last.GetMode() != active || !running(d) {
		t.Fatalf("the promoted target: %v", d.last)
	}
	for p, want := range map[*computeletLike]string{s: "nic-source", d: "nic-target"} {
		if nics := p.last.GetInterfaces(); len(nics) != 1 || nics[0].GetAttachmentId() != want {
			t.Fatalf("machine %s after the migration has the interfaces %v, want eth0 of attachment %s", p.ref.Id, nics, want)
		}
	}
}
