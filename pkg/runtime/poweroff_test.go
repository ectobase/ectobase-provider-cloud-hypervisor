// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// newHung is a machine whose guest runs, without a migration, and ignores the
// power button, on disks that answer nothing: its vm.shutdown hangs.
func newHung(t *testing.T) *standing {
	t.Helper()
	p := newStanding(t, "booted")
	p.s.cancel()
	p.s.wg.Wait()
	rec := p.rec()
	rec.Migration = nil
	if err := p.store.Save(rec); err != nil {
		t.Fatal(err)
	}
	p.vmm.set(func() { p.vmm.hangs, p.vmm.deaf = true, true })
	p.start()
	return p
}

func (p *standing) state() machinev1alpha1.MachineState {
	return p.s.observe(p.t.Context(), p.rec()).GetState()
}

// unit sets what the launcher says of the VMM.
func (p *standing) unit(st launcher.Status) {
	p.units.mu.Lock()
	defer p.units.mu.Unlock()
	p.units.st[standingID] = st
}

func (p *standing) killsFail(n int) {
	p.units.mu.Lock()
	defer p.units.mu.Unlock()
	*p.units.fail = n
}

func (p *standing) tryOn() error {
	_, err := p.s.UpdatePower(p.t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: p.ref, Power: machinev1alpha1.Power_POWER_ON})
	return err
}

// TestAPowerOffOfAHungVMM: an ordinary power off, without a migration, ends as
// the one of a standstill does: the button, the vm.shutdown, the kill. The
// machine is TERMINATED only once no thread of the VMM is left, and nothing
// boots it from the hard stop on, over a restart too.
func TestAPowerOffOfAHungVMM(t *testing.T) {
	p := newHung(t)
	p.killsFail(1 << 20)
	p.power(machinev1alpha1.Power_POWER_OFF)
	p.await("the hard stop", func(r *vmstate.Record) bool { return r.HardStop })
	for _, restarted := range []bool{false, true} {
		if restarted {
			p.s.cancel()
			p.s.wg.Wait()
			p.start()
			if err := p.s.adopt(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.tryOn(); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("POWER_ON during the hard stop, restarted %v: %v, want FAILED_PRECONDITION", restarted, err)
		}
		if got := p.state(); got != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
			t.Errorf("during the hard stop, restarted %v: %v, want PENDING", restarted, got)
		}
	}
	p.await("the vm.shutdown", func(*vmstate.Record) bool { _, _, n := p.vmm.calls(); return n > 0 })
	// Killed, and a thread is left in the kernel.
	p.unit(launcher.Status{State: launcher.Running, Ending: true})
	_, _, before := p.vmm.calls()
	time.Sleep(200 * time.Millisecond)
	if _, _, after := p.vmm.calls(); after > before+1 {
		t.Errorf("%d further vm.shutdowns of a killed VMM", after-before)
	}
	if got := p.state(); got != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
		t.Errorf("with a thread left: %v, want PENDING", got)
	}
	p.killsFail(0)
	p.await("the end", func(r *vmstate.Record) bool {
		return !r.HardStop && p.state() == machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
	})
	if err := p.tryOn(); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("POWER_ON of the TERMINATED machine: %v", err)
	}
	if got := p.vmm.order(); !strings.HasPrefix(got, "button shutdown") || strings.Contains(got, "boot") {
		t.Errorf("the VMM was asked %q", got)
	}
}

// TestAPowerOffThatTheVMMFinishes leaves the VMM, STOPPED, and a POWER_ON
// boots it: the hard stop is over.
func TestAPowerOffThatTheVMMFinishes(t *testing.T) {
	p := newHung(t)
	p.vmm.set(func() { p.vmm.hangs = false })
	p.power(machinev1alpha1.Power_POWER_OFF)
	p.await("STOPPED", func(r *vmstate.Record) bool {
		return !r.HardStop && p.state() == machinev1alpha1.MachineState_MACHINE_STATE_STOPPED
	})
	p.units.mu.Lock()
	killed := len(p.units.killed)
	p.units.mu.Unlock()
	if killed != 0 {
		t.Error("the VMM was killed")
	}
	p.power(machinev1alpha1.Power_POWER_ON)
	if got := p.vmm.order(); got != "button shutdown boot" {
		t.Errorf("the VMM was asked %q", got)
	}
}

// TestAHardStopWaitsForTheMigration: while a send runs nobody knows yet whose
// the guest is, and its VMM is neither shut down nor killed.
func TestAHardStopWaitsForTheMigration(t *testing.T) {
	p := newStanding(t, "booted", eventMigrationStarting)
	p.units.mu.Lock()
	p.units.st[launcher.RelayID(standingID)] = launcher.Status{State: launcher.Running}
	p.units.mu.Unlock()
	p.vmm.set(func() { p.vmm.deaf = true })
	p.power(machinev1alpha1.Power_POWER_OFF)
	time.Sleep(400 * time.Millisecond) // past the graceful timeout
	if got := p.vmm.order(); got != "button" || p.rec().HardStop {
		t.Fatalf("during the send the VMM was asked %q, the hard stop recorded %v", got, p.rec().HardStop)
	}
	p.vmm.event(chapi.EventMigrationFailed)
	p.units.mu.Lock()
	p.units.st[launcher.RelayID(standingID)] = launcher.Status{State: launcher.Exited, ExitCode: 1}
	p.units.mu.Unlock()
	p.await("STOPPED", func(r *vmstate.Record) bool {
		return r.Migration.Phase == phaseFailed && p.state() == machinev1alpha1.MachineState_MACHINE_STATE_STOPPED
	})
}

// TestDeleteWaitsForTheLastThread: DeleteMachine is OK only once no thread of
// the VMM is left; the record stays until then.
func TestDeleteWaitsForTheLastThread(t *testing.T) {
	p := newHung(t)
	p.killsFail(2)
	for i := range 3 {
		_, err := p.s.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: p.ref})
		if want := []codes.Code{codes.Unavailable, codes.Unavailable, codes.OK}[i]; status.Code(err) != want {
			t.Fatalf("DeleteMachine %d: %v, want %v", i, err, want)
		}
		if _, err := p.store.Load(standingID); (err == nil) != (i < 2) {
			t.Errorf("after DeleteMachine %d the record: %v", i, err)
		}
	}
}

// devices makes a sysfs of block devices for the test.
type devices string

func newDevices(t *testing.T) devices {
	t.Helper()
	old := sysClassBlock
	sysClassBlock = t.TempDir()
	t.Cleanup(func() { sysClassBlock = old })
	return devices(sysClassBlock)
}

func (d devices) write(t *testing.T, file, data string) {
	t.Helper()
	path := filepath.Join(string(d), file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stat(inflight string) string {
	return "    1000        0     8000      100     2000        0    16000      200 " + inflight + "      300      300        0        0        0        0        0        0\n"
}

// set makes dev with that many requests, over the devices below it.
func (d devices) set(t *testing.T, dev, iostats, inflight string, below ...string) {
	t.Helper()
	d.write(t, dev+"/queue/iostats", iostats+"\n")
	d.write(t, dev+"/stat", stat(inflight))
	for _, b := range below {
		d.write(t, dev+"/slaves/"+b, "")
		d.write(t, b+"/holders/"+dev, "")
	}
}

// TestNoGuestOnStaleRequests: a VM is not booted, and no disk plugged, while the
// block device has requests outstanding: they are a killed VMM's.
func TestNoGuestOnStaleRequests(t *testing.T) {
	sys := newDevices(t)
	p := newHung(t)
	p.vmm.set(func() { p.vmm.state = chapi.StateCreated })
	p.spec(blockVolume("boot", "/dev/ectobasetest0"))
	for _, left := range []string{"1", "?"} {
		sys.set(t, "ectobasetest0", "1", left)
		if err := p.tryOn(); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "disk boot (/dev/ectobasetest0)") {
			t.Errorf("POWER_ON with %q in flight: %v, want UNAVAILABLE and the disk's name", left, err)
		}
		if got := p.state(); got != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
			t.Errorf("with %q in flight the machine is %v, want PENDING", left, got)
		}
	}
	if got := p.vmm.order(); got != "" {
		t.Errorf("the VMM was asked %q", got)
	}
	sys.set(t, "ectobasetest0", "1", "0")
	if err := p.tryOn(); err != nil {
		t.Fatal(err)
	}
	if got := p.vmm.order(); got != "boot" {
		t.Errorf("the VMM was asked %q, want the boot", got)
	}
	sys.set(t, "ectobasetest0", "1", "3")
	if _, err := p.s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: p.ref, Volume: blockVolume("data", "/dev/ectobasetest0"), Order: order()}); status.Code(err) != codes.Unavailable ||
		!strings.Contains(err.Error(), "disk data (/dev/ectobasetest0) has 3 requests") {
		t.Errorf("AttachVolume: %v, want UNAVAILABLE and the disk's name", err)
	}
}

// spec records the machine's volumes.
func (p *standing) spec(vols ...*machinev1alpha1.Volume) {
	p.t.Helper()
	rec := p.rec()
	if err := rec.SetMachineSpec(spec("", vols...)); err != nil {
		p.t.Fatal(err)
	}
	if err := p.store.Save(rec); err != nil {
		p.t.Fatal(err)
	}
}

func TestStaleRequests(t *testing.T) {
	sys := newDevices(t)
	const uncounted = "queue/iostats is 0; once the storage answers again, set it to 1"
	for _, tt := range []struct {
		name string
		make func()
		want string // in the error; "": none
	}{
		{"nothing outstanding", func() { sys.set(t, "a", "1", "0") }, ""},
		{"outstanding", func() { sys.set(t, "a", "1", "2") }, "has 2 requests"},
		{"not counted", func() { sys.set(t, "a", "0", "0") }, "/a/" + uncounted},
		{"no setting", func() { sys.write(t, "a/stat", stat("0")) }, "is not known"},
		{"no numbers", func() { sys.set(t, "a", "1", "0"); sys.write(t, "a/stat", "1 2 3\n") }, "is not known"},
		// What the Ceph volume plugin stages: a dm device, alone on its rbd.
		{"the plugin's, nothing outstanding", func() { sys.set(t, "a", "1", "0", "rbd1"); sys.set(t, "rbd1", "1", "0") }, ""},
		{"the plugin's, outstanding", func() { sys.set(t, "a", "1", "2", "rbd1"); sys.set(t, "rbd1", "1", "2") }, "has 2 requests"},
		{"the plugin's, its dm not counted", func() { sys.set(t, "a", "0", "0", "rbd1"); sys.set(t, "rbd1", "1", "2") }, "/a/" + uncounted},
		{"the plugin's, its dm counted again since", func() { sys.set(t, "a", "1", "0", "rbd1"); sys.set(t, "rbd1", "1", "2") }, "has 2 requests"},
		{"the plugin's, its rbd not counted", func() { sys.set(t, "a", "1", "0", "rbd1"); sys.set(t, "rbd1", "0", "0") }, "/rbd1/" + uncounted},
		{"two levels below", func() {
			sys.set(t, "a", "1", "0", "dm-1")
			sys.set(t, "dm-1", "1", "0", "rbd1")
			sys.set(t, "rbd1", "1", "1")
		}, "has 1 requests"},
		// A volume group's disk: others always have requests there.
		{"a disk that others use", func() {
			sys.set(t, "a", "1", "0", "sda")
			sys.set(t, "b", "1", "7", "sda")
			sys.set(t, "sda", "0", "7")
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.RemoveAll(string(sys)); err != nil {
				t.Fatal(err)
			}
			tt.make()
			err := staleRequests(blockVolume("data", "/dev/a"))
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "disk data (/dev/a)")) {
				t.Errorf("staleRequests: %v, want %q and the disk's name", err, tt.want)
			}
		})
	}
	// A partition's queue is its disk's.
	if err := os.RemoveAll(string(sys)); err != nil {
		t.Fatal(err)
	}
	sys.set(t, "disk", "1", "5")
	sys.write(t, "disk/disk1/stat", stat("4"))
	if err := os.Symlink("disk/disk1", filepath.Join(string(sys), "disk1")); err != nil {
		t.Fatal(err)
	}
	if err := staleRequests(blockVolume("data", "/dev/disk1")); err == nil || !strings.Contains(err.Error(), "has 4 requests") {
		t.Errorf("staleRequests of a partition: %v", err)
	}
	if err := staleRequests(blockVolume("data", "/dev/ectobasetest1"), blockVolume("null", "/dev/null")); err != nil {
		t.Errorf("staleRequests of what is no block device: %v", err)
	}
}

// blockSetting makes dev's queue/iostats a file whose read blocks, as the
// kernel's does while a write to the queue's settings waits for the storage: the
// open of a FIFO waits for a writer. The returned function is that write's end.
func (d devices) blockSetting(t *testing.T, dev string) (end func()) {
	t.Helper()
	setting := filepath.Join(string(d), dev, "queue/iostats")
	if err := os.Remove(setting); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(setting, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.WriteFile(setting, []byte("1\n"), 0); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); settingsBeingRead() > 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the read does not end")
			}
		}
		if err := os.Remove(setting); err != nil {
			t.Fatal(err)
		}
		d.write(t, dev+"/queue/iostats", "1\n")
	}
}

func settingsBeingRead() int {
	settingReads.Lock()
	defer settingReads.Unlock()
	return len(settingReads.m)
}

// TestASettingThatCannotBeRead: the calls that need the setting are refused, one
// thread waits for it and no more, and no call on the machine waits.
func TestASettingThatCannotBeRead(t *testing.T) {
	sys := newDevices(t)
	sys.set(t, "ectobasetest0", "1", "0")
	p := newHung(t)
	p.vmm.set(func() { p.vmm.state = chapi.StateCreated })
	p.spec(blockVolume("boot", "/dev/ectobasetest0"))
	end := sys.blockSetting(t, "ectobasetest0")

	// Only the first call waits, and does so without the machine's lock.
	first := make(chan error, 1)
	go func() { first <- p.tryOn() }()
	for deadline := time.Now().Add(10 * time.Second); settingsBeingRead() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the setting is not read")
		}
	}
	begun := time.Now()
	if _, err := p.s.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: standingID}); err != nil {
		t.Error(err)
	}
	if took := time.Since(begun); took > settingTimeout/2 {
		t.Errorf("GetMachine waited %s for a disk's setting", took)
	}
	refused := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "(/dev/ectobasetest0)") || !strings.Contains(err.Error(), "cannot be read") {
			t.Errorf("%s: %v, want UNAVAILABLE and the disk's name", what, err)
		}
		if n := settingsBeingRead(); n != 1 {
			t.Errorf("%s: %d reads wait, want 1", what, n)
		}
	}
	refused("the first POWER_ON", <-first)
	begun = time.Now()
	refused("POWER_ON", p.tryOn())
	_, err := p.s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: p.ref, Volume: blockVolume("data", "/dev/ectobasetest0"), Order: order()})
	refused("AttachVolume", err)
	if took := time.Since(begun); took > settingTimeout/2 {
		t.Errorf("later calls waited %s for a disk's setting", took)
	}
	if got := p.state(); got != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
		t.Errorf("the machine is %v, want PENDING", got)
	}
	if got := p.vmm.order(); got != "" {
		t.Errorf("the VMM was asked %q", got)
	}
	end()
	if err := p.tryOn(); err != nil {
		t.Fatal(err)
	}
	if got := p.state(); got != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Errorf("the machine is %v, want RUNNING", got)
	}

	// Requests that are counted: the setting is not touched.
	sys.set(t, "ectobasetest0", "1", "2")
	sys.blockSetting(t, "ectobasetest0")
	if err := staleRequests(blockVolume("data", "/dev/ectobasetest0")); err == nil || !strings.Contains(err.Error(), "has 2 requests") || settingsBeingRead() != 0 {
		t.Errorf("staleRequests: %v, with %d reads of the setting", err, settingsBeingRead())
	}
}
