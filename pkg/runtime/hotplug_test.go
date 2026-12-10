// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func emptyDisk(name string, size int64) *machinev1alpha1.Volume {
	return &machinev1alpha1.Volume{Name: name, Bus: "virtio", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_EmptyDisk{EmptyDisk: &corev1alpha1.EmptyDisk{SizeBytes: size}}}}
}

func TestHotPlug(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", guestVolume(t)))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	con := h.serial(t, r.Id)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)

	// A disk and a NIC, twice: Attach is idempotent.
	data, nic := emptyDisk("data", 16<<20), tapInterface("eth0")
	for range 2 {
		if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: nic}); err != nil {
			t.Fatal(err)
		}
	}
	m := h.wait(t, r.Id, "the hot-plugged devices", func(m *machinev1alpha1.Machine) bool {
		return slices.Contains(names(m.GetVolumes()), "data") && slices.Contains(names(m.GetInterfaces()), "eth0")
	})
	if got := names(m.GetVolumes()); !slices.Equal(got, []string{"root", "data"}) {
		t.Fatalf("volumes %v", got)
	}
	// The guest sees them once it has handled the ACPI hot-plug: the boot
	// disk is vda, the config disk vdb.
	guestHas(t, con, "ls /sys/block", "vdc")
	guestHas(t, con, "ls /sys/class/net", "eth0")

	other := proto.CloneOf(data)
	other.Device = emptyDisk("data", 32<<20).GetDevice()
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: other}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("another volume of the same name: %v, want CONFLICT", err)
	}
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "root"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("detaching the boot volume: %v, want FailedPrecondition", err)
	}
	for range 2 {
		if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: "eth0"}); err != nil {
			t.Fatal(err)
		}
	}
	h.wait(t, r.Id, "the unplugged devices", func(m *machinev1alpha1.Machine) bool {
		return !slices.Contains(names(m.GetVolumes()), "data") && len(m.GetInterfaces()) == 0
	})
	guestHas(t, con, "ls /sys/class/net", "lo")

	// Cold: plugged while the VM is off, there after it boots.
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: emptyDisk("cold", 8<<20)}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_ON}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	booted := h.serial(t, r.Id)
	booted.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	guestHas(t, booted, "ls /sys/block", "vdc")

	// A superseded machine's hot-plug is STALE_EPOCH.
	h.create(t, ref(unique("m"), r.MachineId, 2), active, spec(""))
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: emptyDisk("late", 1<<20)}); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Fatalf("hot-plug of a superseded machine: %v, want STALE_EPOCH", err)
	}
}
