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

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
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
	// Detach answers Unavailable until the guest has ejected the device,
	// and GetMachine shows the device meanwhile: once Detach succeeds, the
	// device is gone from the VMM and from the guest, so the poollet may
	// unstage the volume.
	detached := func(what string, shown func(*machinev1alpha1.Machine) bool, call func() error) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			err := call()
			if err == nil {
				return
			}
			if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
				t.Fatalf("detaching %s: %v", what, err)
			}
			resp, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id})
			if err != nil || !shown(resp.GetMachine()) {
				t.Fatalf("GetMachine while %s is being detached: %v, %v", what, resp.GetMachine(), err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	detached("volume data", func(m *machinev1alpha1.Machine) bool { return slices.Contains(names(m.GetVolumes()), "data") }, func() error {
		_, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data"})
		return err
	})
	assertUnplugged(t, h, r.Id, volumeID("data"))
	guestLacks(t, con, "ls /sys/block", "vdc")
	detached("interface eth0", func(m *machinev1alpha1.Machine) bool { return slices.Contains(names(m.GetInterfaces()), "eth0") }, func() error {
		_, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: "eth0"})
		return err
	})
	assertUnplugged(t, h, r.Id, interfaceID("eth0"))
	guestLacks(t, con, "ls /sys/class/net", "eth0")
	// Detach is idempotent.
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: "eth0"}); err != nil {
		t.Fatal(err)
	}
	resp, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id})
	if err != nil {
		t.Fatal(err)
	}
	if m := resp.GetMachine(); slices.Contains(names(m.GetVolumes()), "data") || len(m.GetInterfaces()) != 0 {
		t.Fatalf("after Detach: volumes %v, interfaces %v", names(m.GetVolumes()), names(m.GetInterfaces()))
	}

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

// assertUnplugged checks that machine id's VMM has no device devID, not
// even one the guest has yet to eject.
func assertUnplugged(t *testing.T, h *host, id, devID string) {
	t.Helper()
	info, err := h.srv.client(id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.Has(devID) {
		t.Fatalf("the VMM still has device %s: %+v", devID, info)
	}
}

// A guest that never ejects (the firmware alone, without a disk) keeps
// a detached volume: Detach and a new Attach of it are UNAVAILABLE, and
// GetMachine shows it, until the VM stops and the VMM lets go.
func TestDetachWaitsForTheGuest(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	data := emptyDisk("data", 16<<20)
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data"}); status.Code(err) != codes.Unavailable {
			t.Fatalf("DetachVolume of a volume the guest keeps: %v, want Unavailable", err)
		}
		time.Sleep(time.Second)
	}
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data}); status.Code(err) != codes.Unavailable {
		t.Fatalf("AttachVolume of a volume being detached: %v, want Unavailable", err)
	}
	resp, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id})
	if err != nil || !slices.Contains(names(resp.GetMachine().GetVolumes()), "data") {
		t.Fatalf("GetMachine while the volume is being detached: %v, %v", resp.GetMachine(), err)
	}

	// Stopped, the VM has no devices to eject: the detach finishes, and
	// the Attach that was waiting for it plugs the volume again (cold).
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data}); err != nil {
		t.Fatalf("AttachVolume once the VM stopped: %v", err)
	}
	if info, err := h.srv.client(r.Id).Info(ctx); err != nil || info.Disk(volumeID("data")) == nil {
		t.Fatalf("the VMM after the re-Attach: %+v, %v", info, err)
	}
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data"}); err != nil {
		t.Fatalf("DetachVolume of a stopped VM's volume: %v", err)
	}
	assertUnplugged(t, h, r.Id, volumeID("data"))
	rec, err := h.srv.store.Load(r.Id)
	if err != nil || len(rec.Detaching) != 0 {
		t.Fatalf("the record after the detach: %+v, %v", rec, err)
	}
}

// A crash between the plug and the record leaves the device in the VMM
// only: a repeated Attach records it. A different device of that id is
// CONFLICT.
func TestAttachAfterACrashBeforeTheRecord(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	dir, c := h.srv.store.Dir(r.Id), h.srv.client(r.Id)

	data, nic := emptyDisk("data", 16<<20), tapInterface("eth0")
	if err := prepareVolume(dir, data); err != nil {
		t.Fatal(err)
	}
	if err := c.AddDisk(ctx, diskConfig(data)); err != nil {
		t.Fatal(err)
	}
	if err := h.srv.addNet(ctx, c, nic); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data}); err != nil {
		t.Fatalf("AttachVolume of a plugged, unrecorded volume: %v", err)
	}
	if _, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: nic}); err != nil {
		t.Fatalf("AttachInterface of a plugged, unrecorded interface: %v", err)
	}
	m := h.wait(t, r.Id, "the recorded devices", func(m *machinev1alpha1.Machine) bool {
		return slices.Contains(names(m.GetVolumes()), "data") && slices.Contains(names(m.GetInterfaces()), "eth0")
	})
	if !proto.Equal(m.GetVolumes()[0], data) {
		t.Fatalf("volume %v, want %v", m.GetVolumes()[0], data)
	}

	ro := emptyDisk("ro", 8<<20)
	if err := prepareVolume(dir, ro); err != nil {
		t.Fatal(err)
	}
	if err := c.AddDisk(ctx, diskConfig(ro)); err != nil {
		t.Fatal(err)
	}
	ro.ReadOnly = true
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: ro}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("AttachVolume of another plugged volume of that name: %v, want CONFLICT", err)
	}
}

// A migration target is not hot-plugged, neither before PrepareMigration
// nor while it receives.
func TestHotPlugOfATargetIsModeConflict(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 2)
	h.create(t, r, corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET, spec(""))
	calls := map[string]func() error{
		"AttachVolume": func() error {
			_, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: emptyDisk("data", 1<<20)})
			return err
		},
		"DetachVolume": func() error {
			_, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data"})
			return err
		},
		"AttachInterface": func() error {
			_, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: tapInterface("eth0")})
			return err
		},
		"DetachInterface": func() error {
			_, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: "eth0"})
			return err
		},
	}
	check := func(when string) {
		t.Helper()
		for name, call := range calls {
			if err := call(); eristatus.Reason(err) != eristatus.ReasonModeConflict {
				t.Errorf("%s on a migration target %s: %v, want MODE_CONFLICT", name, when, err)
			}
		}
	}
	check("before PrepareMigration")
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Running {
		t.Fatalf("the receiver's unit is %v after PrepareMigration", st.State)
	}
	check("that receives")
}
