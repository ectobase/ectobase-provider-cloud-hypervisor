// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// TestNoGuestOnStaleRequests: a disk that still has requests of a killed VMM
// outstanding is not given to a guest: no boot and no hot-plug, and the refusal
// names the disk.
func TestNoGuestOnStaleRequests(t *testing.T) {
	old := sysClassBlock
	sysClassBlock = t.TempDir()
	t.Cleanup(func() { sysClassBlock = old })
	dir := filepath.Join(sysClassBlock, "ectobasetest0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	inflight := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, "inflight"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := newHung(t)
	p.vmm.set(func() { p.vmm.state = chapi.StateCreated })
	rec := p.rec()
	if err := rec.SetMachineSpec(spec("", blockVolume("boot", "/dev/ectobasetest0"))); err != nil {
		t.Fatal(err)
	}
	if err := p.store.Save(rec); err != nil {
		t.Fatal(err)
	}
	for _, left := range []string{"       0        1\n", "       1        0\n", "?"} {
		inflight(left)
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
	inflight("       0        0\n")
	if err := p.tryOn(); err != nil {
		t.Fatal(err)
	}
	if got := p.vmm.order(); got != "boot" {
		t.Errorf("the VMM was asked %q, want the boot", got)
	}
	inflight("       0        3\n")
	if _, err := p.s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: p.ref, Volume: blockVolume("data", "/dev/ectobasetest0")}); status.Code(err) != codes.Unavailable ||
		!strings.Contains(err.Error(), "disk data (/dev/ectobasetest0) has 3 requests") {
		t.Errorf("AttachVolume: %v, want UNAVAILABLE and the disk's name", err)
	}
	if err := staleRequests(blockVolume("data", "/dev/ectobasetest1"), blockVolume("null", "/dev/null")); err != nil {
		t.Errorf("staleRequests of what is no block device: %v", err)
	}
}
