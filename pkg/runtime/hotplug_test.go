// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// A later activation cannot excuse a warning for an ordinary live add.
func driverReady(t *testing.T, name string, got machinev1alpha1.GuestActivation) bool {
	t.Helper()
	if got == silent {
		t.Fatalf("no activation for %s", name)
	}
	return got == activated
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
	data, nic := fileDisk(t, "data", 16<<20), tapInterface("eth0")
	data.AttachmentId, nic.AttachmentId = "va-data", "nic-eth0"
	for range 2 {
		if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data, Order: order()}); err != nil {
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
	if h.srv.vmmVersion == PinnedVMM {
		h.wait(t, r.Id, "both guest drivers", func(m *machinev1alpha1.Machine) bool {
			disk := driverReady(t, "data", m.GetVolumeActivation()["va-data"])
			card := driverReady(t, "eth0", m.GetInterfaceActivation()["nic-eth0"])
			return disk && card
		})
	}

	other := proto.CloneOf(data)
	other.Device = fileDisk(t, "data", 32<<20).GetDevice()
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: other, Order: order()}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("another volume of the same name: %v, want CONFLICT", err)
	}
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "root", Order: order()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("detaching the boot volume: %v, want FailedPrecondition", err)
	}
	// GetMachine reports each device's attachment_id, and a Detach naming
	// another attachment of the name is CONFLICT: the device stays.
	if v := m.GetVolumes()[1]; v.GetAttachmentId() != "va-data" {
		t.Fatalf("volume data's attachment_id = %q, want va-data", v.GetAttachmentId())
	}
	if i := m.GetInterfaces()[0]; i.GetAttachmentId() != "nic-eth0" {
		t.Fatalf("interface eth0's attachment_id = %q, want nic-eth0", i.GetAttachmentId())
	}
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data", AttachmentId: "va-other", Order: order()}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("detaching volume data of another attachment: %v, want CONFLICT", err)
	}
	if _, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: "eth0", AttachmentId: "nic-other"}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("detaching interface eth0 of another attachment: %v, want CONFLICT", err)
	}
	assertPlugged(t, h, r.Id, volumeID("data"))
	assertPlugged(t, h, r.Id, interfaceID("eth0"))
	// Detach answers Unavailable until the guest has ejected the device,
	// and GetMachine shows the device meanwhile: once Detach succeeds, the
	// device is gone from the VMM and from the guest, so the computelet may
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
		_, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data", AttachmentId: "va-data", Order: order()})
		return err
	})
	assertUnplugged(t, h, r.Id, volumeID("data"))
	guestLacks(t, con, "ls /sys/block", "vdc")
	detached("interface eth0", func(m *machinev1alpha1.Machine) bool { return slices.Contains(names(m.GetInterfaces()), "eth0") }, func() error {
		_, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: "eth0", AttachmentId: "nic-eth0"})
		return err
	})
	assertUnplugged(t, h, r.Id, interfaceID("eth0"))
	guestLacks(t, con, "ls /sys/class/net", "eth0")
	// Detach is idempotent.
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data", Order: order()}); err != nil {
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

	if m := resp.GetMachine(); len(m.GetVolumeActivation()) != 0 || len(m.GetInterfaceActivation()) != 0 {
		t.Fatal("a detached device still has a driver observation")
	}

	// Cold: plugged while the VM is off, there after it boots.
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: fileDisk(t, "cold", 8<<20), Order: order()}); err != nil {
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
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: fileDisk(t, "late", 1<<20), Order: order()}); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Fatalf("hot-plug of a superseded machine: %v, want STALE_EPOCH", err)
	}
}

// Leave the new disk without a driver in this test guest, then ask Linux
// to probe it. Nothing changes in the attachment or the VMM in between.
func TestActivationInGuest(t *testing.T) {
	h := newHost(t, nil)
	if h.srv.vmmVersion != PinnedVMM {
		t.Skip("only the pinned VMM reports driver activation")
	}
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", guestVolume(t)))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	con := h.serial(t, r.Id)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	guestHas(t, con, "echo 0 > /sys/bus/virtio/drivers_autoprobe && echo probe-$(cat /sys/bus/virtio/drivers_autoprobe)", "probe-0")

	data := fileDisk(t, "data", 16<<20)
	data.AttachmentId = "va-data"
	start := time.Now()
	if _, err := h.client.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data, Order: order()}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "the disk waiting for a driver", func(m *machinev1alpha1.Machine) bool {
		return slices.Contains(names(m.GetVolumes()), "data") && m.GetVolumeActivation()["va-data"] == silent
	})
	if time.Since(start) < 30*time.Second {
		t.Fatal("the runtime reported the missing activation too early")
	}
	guestHas(t, con, "test ! -e /sys/block/vdc && echo absent-$((1))", "absent-1")
	guestRun(t, con, "echo 1 > /sys/bus/virtio/drivers_autoprobe && "+
		`for d in /sys/bus/virtio/devices/*; do test -e "$d/driver" || echo "${d##*/}" > /sys/bus/virtio/drivers_probe; done`)
	guestHas(t, con, "ls /sys/block", "vdc")
	h.wait(t, r.Id, "the guest driver", func(m *machinev1alpha1.Machine) bool {
		return m.GetVolumeActivation()["va-data"] == activated
	})
}

// Fill a Linux guest with 28 live adds. Let it handle each ACPI
// notification before adding the next device. The target inherits
// the whole set and has no live adds of its own to report.
func TestActivationAcrossMove(t *testing.T) {
	ca := certtest.NewCA(t)
	src := newHost(t, ca)
	if src.srv.vmmVersion != PinnedVMM {
		t.Skip("only the pinned VMM reports driver activation")
	}
	s := spec("", guestVolume(t))
	s.Resources.MemoryBytes = 512 << 20
	mid := unique("machine")
	p := &pair{src: src, dst: newHost(t, ca), sspec: s, attempt: unique("attempt"),
		sref: ref(unique("m"), mid, 1), dref: ref(unique("m"), mid, 2)}
	src.create(t, p.sref, active, s)
	con := src.console(t, p.sref)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	nic := card("eth0")
	if err := src.attachCard(t.Context(), p.sref, nic); err != nil {
		t.Fatal(err)
	}
	src.wait(t, p.sref.Id, "the tap driver", func(m *machinev1alpha1.Machine) bool {
		return driverReady(t, nic.GetName(), m.GetInterfaceActivation()[nic.GetAttachmentId()])
	})
	s.Interfaces = []*machinev1alpha1.Interface{nic}
	for i := range 27 {
		d := dataDisk(t, fmt.Sprintf("disk%d", i))
		if err := src.attach(t.Context(), p.sref, d, order()); err != nil {
			t.Fatal(err)
		}
		s.Volumes = append(s.Volumes, d)
		src.wait(t, p.sref.Id, d.GetName(), func(m *machinev1alpha1.Machine) bool {
			ready := driverReady(t, nic.GetName(), m.GetInterfaceActivation()[nic.GetAttachmentId()])
			for _, disk := range s.GetVolumes()[1:] {
				if !driverReady(t, disk.GetName(), m.GetVolumeActivation()[disk.GetAttachmentId()]) {
					ready = false
				}
			}
			return ready
		})
	}
	dst := proto.CloneOf(s)
	dst.Interfaces[0].Device = tapInterface("eth0").GetDevice()
	p.dst.create(t, p.dref, target, dst)
	p.dst.wait(t, p.dref.Id, "the migration target", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	quiet := func(h *host, r *machinev1alpha1.MachineRef) {
		t.Helper()
		got, err := h.client.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: r.Id})
		if err != nil {
			t.Fatal(err)
		}
		if m := got.GetMachine(); len(m.GetInterfaceActivation()) != 0 || len(m.GetVolumeActivation()) != 0 {
			t.Errorf("%s carried driver observations across a move", r.Id)
		}
	}
	p.migrate(t, p.prepare(t))
	quiet(src, p.sref)
	if st := p.outcome(t); st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("migration %v", st)
	}
	p.receivedAtTarget(t)
	quiet(p.dst, p.dref)
	moved := p.promote(t)
	guestHas(t, moved, "cat /sys/block/vd*/serial", s.Volumes[27].GetSerial())
	guestHas(t, moved, "ls /sys/class/net", "eth0")
	quiet(p.dst, p.dref)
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

// assertPlugged checks that machine id's VMM has device devID.
func assertPlugged(t *testing.T, h *host, id, devID string) {
	t.Helper()
	info, err := h.srv.client(id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !info.Has(devID) {
		t.Fatalf("the VMM lacks device %s: %+v", devID, info)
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
	data := fileDisk(t, "data", 16<<20)
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data, Order: order()}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data", Order: order()}); status.Code(err) != codes.Unavailable {
			t.Fatalf("DetachVolume of a volume the guest keeps: %v, want Unavailable", err)
		}
		time.Sleep(time.Second)
	}
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data, Order: order()}); status.Code(err) != codes.Unavailable {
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
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data, Order: order()}); err != nil {
		t.Fatalf("AttachVolume once the VM stopped: %v", err)
	}
	if info, err := h.srv.client(r.Id).Info(ctx); err != nil || info.Disk(volumeID("data")) == nil {
		t.Fatalf("the VMM after the re-Attach: %+v, %v", info, err)
	}
	if _, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data", Order: order()}); err != nil {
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
	c := h.srv.client(r.Id)

	data, nic := fileDisk(t, "data", 16<<20), tapInterface("eth0")
	data.AttachmentId, nic.AttachmentId = "va-data", "nic-eth0"
	if err := h.srv.prepareVolume(r.Id, data); err != nil {
		t.Fatal(err)
	}
	// The provider chose no MAC: the VMM did, and it says nothing.
	nic.Mac = ""
	rec, err := h.srv.store.Load(r.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.plugDisk(ctx, c, rec, data); err != nil {
		t.Fatal(err)
	}
	if err := h.srv.plugNet(ctx, c, rec, nic); err != nil {
		t.Fatal(err)
	}
	// The interface's next attachment, the same but for its id and tap: the
	// VMM has the device of the one before.
	next := proto.CloneOf(nic)
	next.AttachmentId, next.Device = "nic-next", tapInterface("eth0").GetDevice()
	if _, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: next}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("AttachInterface while the VMM has the device of another attachment: %v, want CONFLICT", err)
	}
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: data, Order: order()}); err != nil {
		t.Fatalf("AttachVolume of a plugged, unrecorded volume: %v", err)
	}
	if _, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: nic}); err != nil {
		t.Fatalf("AttachInterface of a plugged, unrecorded interface: %v", err)
	}
	m := h.wait(t, r.Id, "the recorded devices", func(m *machinev1alpha1.Machine) bool {
		return slices.Contains(names(m.GetVolumes()), "data") && slices.Contains(names(m.GetInterfaces()), "eth0")
	})
	if !proto.Equal(m.GetVolumes()[0], data) || !proto.Equal(m.GetInterfaces()[0], nic) {
		t.Fatalf("volume %v, interface %v, want %v and %v", m.GetVolumes()[0], m.GetInterfaces()[0], data, nic)
	}
	if rec, err = h.srv.store.Load(r.Id); err != nil || len(rec.Attaching) != 0 {
		t.Fatalf("the record after the attach: %+v, %v", rec, err)
	}

	ro := fileDisk(t, "ro", 8<<20)
	if err := h.srv.prepareVolume(r.Id, ro); err != nil {
		t.Fatal(err)
	}
	if rec, err = h.srv.store.Load(r.Id); err != nil {
		t.Fatal(err)
	}
	if err := h.srv.plugDisk(ctx, c, rec, ro); err != nil {
		t.Fatal(err)
	}
	ro.ReadOnly = true
	if _, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: ro, Order: order()}); eristatus.Reason(err) != eristatus.ReasonConflict {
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
			_, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: fileDisk(t, "data", 1<<20), Order: order()})
			return err
		},
		"DetachVolume": func() error {
			_, err := h.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: "data", Order: order()})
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
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: unique("attempt")}); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Running {
		t.Fatalf("the receiver's unit is %v after PrepareMigration", st.State)
	}
	check("that receives")
}

// TestHotplugWaitsForTheMigration checks that a machine's devices are fixed
// for its whole live migration, not only during the Migrate call: while the
// asynchronous send runs, an attach or detach that would change the VMM's
// devices is FAILED_PRECONDITION (transient, no ERI reason), and repeats of
// what is done already answer as before; GetMachine and CancelMigration go
// on. Once the attempt ended, hot-plug works again.
func TestHotplugWaitsForTheMigration(t *testing.T) {
	// The guest's counter workload touches its memory: the send of 1 GiB at
	// 20 MB/s (slowly) runs for most of a minute.
	s := counterSpec(t, 1<<30)
	s.Volumes = append(s.Volumes, blockVolume("data", blockFile(t, 16<<20)))
	p := newPair(t, s)
	p.slowly()
	p.src.console(t, p.sref).WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	ctx := t.Context()
	endpoint := p.prepare(t)
	p.migrate(t, endpoint)
	deferred := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" || !strings.Contains(err.Error(), "is migrating") {
			t.Fatalf("%s during the migration: %v, want a transient FAILED_PRECONDITION", what, err)
		}
	}
	data2 := blockVolume("data2", blockFile(t, 16<<20))
	nic := tapInterface("eth1")
	// The migration runs for most of a minute; each call is made while it does.
	for range 2 {
		_, err := p.src.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: p.sref, Volume: data2, Order: order()})
		deferred("AttachVolume", err)
		_, err = p.src.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: p.sref, Name: "data", Order: order()})
		deferred("DetachVolume", err)
		_, err = p.src.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: p.sref, Interface: nic})
		deferred("AttachInterface", err)
		_, err = p.src.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: p.sref, Name: "eth0"})
		deferred("DetachInterface", err)
		// What is done already: as before.
		if _, err := p.src.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: p.sref, Volume: s.GetVolumes()[1], Order: order()}); err != nil {
			t.Fatalf("a repeated AttachVolume of an attached volume during the migration: %v", err)
		}
		if _, err := p.src.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: p.sref, Name: "none", Order: order()}); err != nil {
			t.Fatalf("DetachVolume of an unknown volume during the migration: %v", err)
		}
		m, err := p.src.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: p.sref.Id})
		if err != nil || m.GetMachine().GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING {
			t.Fatalf("GetMachine during the migration: %v, %v; want it RUNNING", m, err)
		}
		time.Sleep(2 * time.Second)
	}
	if _, err := p.src.client.CancelMigration(ctx, p.cancelReq()); err != nil {
		t.Fatal(err)
	}
	if st := p.outcome(t); st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED {
		t.Fatalf("migration %v, want CANCELLED", st)
	}

	// Ended: hot-plug works again.
	if _, err := p.src.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: p.sref, Volume: data2, Order: order()}); err != nil {
		t.Fatalf("AttachVolume after the migration: %v", err)
	}
}

// A detach that the guest has not completed keeps the device set open: a Migrate
// is refused, transiently. The guest is the firmware alone, without a disk: it
// never ejects, where a Linux may do so before the Migrate.
func TestMigrateWaitsForADetach(t *testing.T) {
	p := newPair(t, spec(""))
	ctx := t.Context()
	endpoint := p.prepare(t)
	data := blockVolume("data", blockFile(t, 16<<20))
	if _, err := p.src.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: p.sref, Volume: data, Order: order()}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.src.client.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: p.sref, Name: "data", Order: order()}); status.Code(err) != codes.Unavailable {
		t.Fatalf("DetachVolume of a device the guest keeps: %v, want UNAVAILABLE", err)
	}
	_, err := p.src.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: p.sref, TargetEndpoint: endpoint, AttemptId: unique("attempt")})
	if status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" || !strings.Contains(err.Error(), "being hot-unplugged") {
		t.Fatalf("Migrate during a pending detach: %v, want a transient FAILED_PRECONDITION", err)
	}
}

// blockFile is a sparse file of size bytes for a block_path volume.
func blockFile(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(chtest.ShortDir(t, "blk-"), "disk.raw")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	return path
}
