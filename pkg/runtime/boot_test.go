// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

const (
	statePending    = machinev1alpha1.MachineState_MACHINE_STATE_PENDING
	stateRunning    = machinev1alpha1.MachineState_MACHINE_STATE_RUNNING
	stateStopped    = machinev1alpha1.MachineState_MACHINE_STATE_STOPPED
	stateTerminated = machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
)

// newUnbooted is a machine that is Created and was never booted.
func newUnbooted(t *testing.T) *standing {
	t.Helper()
	p := newHung(t)
	p.s.cancel()
	p.s.wg.Wait()
	rec := p.rec()
	rec.Booted = false
	if err := p.store.Save(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.store.Dir(standingID), configImage), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p.events()
	p.vmm.event("starting", "started")
	p.vmm.set(func() { p.vmm.state, p.vmm.hangs = chapi.StateCreated, false })
	p.callTimeout = 200 * time.Millisecond
	p.start()
	return p
}

// events replaces the VMM's events file.
func (p *standing) events(lines ...string) {
	p.t.Helper()
	if err := os.WriteFile(p.vmm.path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *standing) create() (machinev1alpha1.MachineState, error) {
	p.t.Helper()
	spec, err := p.rec().MachineSpec()
	if err != nil {
		p.t.Fatal(err)
	}
	r, err := p.s.CreateMachine(p.t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: p.ref, Mode: corev1alpha1.GrantMode_GRANT_MODE_ACTIVE, Spec: spec})
	return r.GetMachine().GetState(), err
}

func (p *standing) kills() int {
	p.units.mu.Lock()
	defer p.units.mu.Unlock()
	return len(p.units.killed)
}

// failsToBoot is a CreateMachine whose vm.boot fails, or hangs.
func (p *standing) failsToBoot() {
	p.t.Helper()
	if _, err := p.create(); status.Code(err) != codes.Unavailable {
		p.t.Fatalf("CreateMachine: %v, want UNAVAILABLE", err)
	}
	if p.rec().Booting == nil {
		p.t.Fatal("no vm.boot is recorded")
	}
	if got := p.state(); got != statePending {
		p.t.Fatalf("the machine is %v, want PENDING", got)
	}
}

// TestABootThatFailedIsRepeated: a vm.boot that failed late leaves a VM that no
// vm.boot starts. It never ran, by the VMM's events: it is cleared and booted
// again, in the same VMM.
func TestABootThatFailedIsRepeated(t *testing.T) {
	p := newUnbooted(t)
	p.vmm.set(func() { p.vmm.locked = true })
	p.failsToBoot()
	p.failsToBoot()
	p.restart()
	p.failsToBoot()
	p.vmm.set(func() { p.vmm.locked = false })
	if got, err := p.create(); err != nil || got != stateRunning {
		t.Fatalf("CreateMachine with the lock gone: %v, %v", got, err)
	}
	if got := p.vmm.order(); got != "boot shutdown boot shutdown boot shutdown boot" || p.kills() != 0 {
		t.Errorf("the VMM was asked %q and killed %d times", got, p.kills())
	}
	if rec := p.rec(); !rec.Booted || rec.Booting != nil {
		t.Errorf("the record: booted %v, booting %v", rec.Booted, rec.Booting)
	}
}

// TestNoProofThatTheGuestNeverRan: the events do not prove it, so the VMM is
// killed and the machine has ended, whoever asks, also after a restart.
func TestNoProofThatTheGuestNeverRan(t *testing.T) {
	record := func(name string) string {
		return `{"timestamp":{"secs":1,"nanos":0},"source":"vm","event":"` + name + `"}`
	}
	for _, tt := range []struct {
		name   string
		before func(p *standing) // the vm.boot
		after  func(p *standing)
	}{
		{"no file", nil, func(p *standing) { _ = os.Remove(p.vmm.path) }},
		{"cannot be read", nil, func(p *standing) { _ = os.Remove(p.vmm.path); _ = os.Mkdir(p.vmm.path, 0o700) }},
		{"ends in half a line", nil, func(p *standing) {
			p.events(record("starting"), record("started"), record("booting"), `{"timestamp":{"secs":1,"na`)
		}},
		{"not events", nil, func(p *standing) { p.events(record("starting"), record("started"), "\x00\x00") }},
		{"fewer than before the boot", nil, func(p *standing) { p.events(record("starting")) }},
		{"no file at the boot", func(p *standing) { _ = os.Remove(p.vmm.path) }, nil},
		{"half a line at the boot", func(p *standing) { p.events(record("starting"), `{"timest`) }, func(p *standing) {
			p.events(record("starting"), record("started"), record("booting"))
		}},
	} {
		for _, restarted := range []bool{false, true} {
			name := tt.name
			if restarted {
				name += ", restarted"
			}
			t.Run(name, func(t *testing.T) {
				p := newUnbooted(t)
				p.vmm.set(func() { p.vmm.locked = true })
				if tt.before != nil {
					tt.before(p)
				}
				p.failsToBoot()
				if tt.after != nil {
					tt.after(p)
				}
				p.vmm.set(func() { p.vmm.locked = false })
				if restarted {
					p.restart()
				}
				for range 2 {
					if got, err := p.create(); err != nil || got != stateTerminated {
						t.Fatalf("CreateMachine: %v, %v; want TERMINATED", got, err)
					}
				}
				if got := p.vmm.order(); got != "boot" || p.kills() != 1 {
					t.Errorf("the VMM was asked %q and killed %d times", got, p.kills())
				}
			})
		}
	}
}

// TestAnEarlierBootIsNoProof: a "booted" that may be from an earlier vm.boot of
// this VMM says nothing of the last one, which failed.
func TestAnEarlierBootIsNoProof(t *testing.T) {
	p := newUnbooted(t)
	rec := p.rec()
	rec.Booted = true
	if err := p.store.Save(rec); err != nil {
		t.Fatal(err)
	}
	p.vmm.event("booting", "booted", "shutdown")
	whole, err := os.ReadFile(p.vmm.path)
	if err != nil {
		t.Fatal(err)
	}
	p.events(string(whole), `{"timest`) // as the vm.boot is sent
	p.vmm.set(func() { p.vmm.locked = true })
	if err := p.tryOn(); status.Code(err) != codes.Unavailable {
		t.Fatalf("POWER_ON: %v, want UNAVAILABLE", err)
	}
	p.events(string(whole))
	p.vmm.set(func() { p.vmm.locked = false })
	if got := p.state(); got != statePending {
		t.Errorf("after the vm.boot that failed the machine is %v, want PENDING", got)
	}
	if err := p.tryOn(); err != nil {
		t.Errorf("POWER_ON again: %v", err)
	}
	if got := p.state(); got != stateTerminated || p.vmm.order() != "boot" || p.kills() != 1 {
		t.Errorf("the machine is %v, the VMM was asked %q and killed %d times", got, p.vmm.order(), p.kills())
	}
}

// TestAVMMStartsWithoutAnEarlierOnesEvents: the events that are there are never
// an earlier VMM's; those of one that runs stay until it is killed.
func TestAVMMStartsWithoutAnEarlierOnesEvents(t *testing.T) {
	for _, st := range []launcher.Status{{}, {State: launcher.Exited}, {State: launcher.Running}} {
		p := newUnbooted(t)
		p.vmm.event("booting", "booted")
		p.unit(st)
		p.killsFail(1)
		err := p.s.startUnit(t.Context(), standingID, spec(""))
		_, serr := os.Stat(p.vmm.path)
		if st.State == launcher.Unknown {
			if err != nil || !errors.Is(serr, os.ErrNotExist) || p.kills() != 0 {
				t.Errorf("no unit: %v, the events: %v, killed %d times", err, serr, p.kills())
			}
			continue
		}
		if err == nil || serr != nil {
			t.Errorf("unit %+v, which does not end: %v, the events: %v", st, err, serr)
		}
	}
}

// deadAtBoot is a machine whose first vm.boot hangs in the kernel on dead
// storage. back is the storage's return: the VMM is in state then.
func deadAtBoot(t *testing.T) (p *standing, back func(state string, events ...string)) {
	t.Helper()
	p = newUnbooted(t)
	dead := make(chan struct{})
	p.vmm.set(func() { p.vmm.dead = dead })
	p.failsToBoot()
	return p, func(state string, events ...string) {
		p.vmm.set(func() {
			p.vmm.state, p.vmm.dead, p.vmm.busy = state, nil, nil
			p.vmm.event(events...)
		})
		close(dead)
	}
}

// TestALateBootIsABoot: the guest runs once the storage is back, though its
// vm.boot was given up. It powers itself off, and is not started again.
func TestALateBootIsABoot(t *testing.T) {
	for _, asked := range []bool{false, true} { // while the guest ran
		p, back := deadAtBoot(t)
		back(chapi.StateRunning, "booted")
		if asked {
			if got, err := p.s.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: standingID}); err != nil || got.GetMachine().GetState() != stateRunning {
				t.Fatalf("GetMachine: %v, %v", got, err)
			}
			if rec := p.rec(); !rec.Booted || rec.Booting != nil {
				t.Errorf("GetMachine answered before the boot was recorded: booted %v, booting %v", rec.Booted, rec.Booting)
			}
		}
		p.restart()
		p.vmm.set(func() { p.vmm.state = chapi.StateCreated; p.vmm.event("shutdown") })
		for range 2 {
			if got, err := p.create(); err != nil || got != stateStopped {
				t.Fatalf("CreateMachine after the guest powered itself off: %v, %v; want STOPPED", got, err)
			}
		}
		if got := p.vmm.order(); got != "boot" || p.kills() != 0 {
			t.Errorf("the VMM was asked %q and killed %d times", got, p.kills())
		}
	}
}

// TestPowerOffOfAFirstBootOnDeadStorage: the VMM is in the kernel, in its first
// vm.boot. The machine has not stopped before no thread of it is left.
func TestPowerOffOfAFirstBootOnDeadStorage(t *testing.T) {
	p, _ := deadAtBoot(t)
	p.killsFail(1 << 20)
	p.power(machinev1alpha1.Power_POWER_OFF)
	for _, restarted := range []bool{false, true} {
		if restarted {
			p.restart()
			if err := p.s.adopt(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		n := p.kills()
		p.await("two more kills", func(*vmstate.Record) bool {
			if got := p.state(); got != statePending {
				t.Fatalf("with a thread in the kernel, restarted %v, the machine is %v, want PENDING", restarted, got)
			}
			return p.kills() >= n+2
		})
	}
	p.killsFail(0)
	p.await("TERMINATED", func(*vmstate.Record) bool {
		got := p.state()
		if got != statePending && got != stateTerminated {
			t.Fatalf("the machine is %v", got)
		}
		return got == stateTerminated
	})
}

// TestDeleteOfAFirstBootOnDeadStorage: UNAVAILABLE until no thread is left.
func TestDeleteOfAFirstBootOnDeadStorage(t *testing.T) {
	p, _ := deadAtBoot(t)
	p.killsFail(2)
	for i, want := range []codes.Code{codes.Unavailable, codes.Unavailable, codes.OK} {
		if _, err := p.s.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: p.ref}); status.Code(err) != want {
			t.Fatalf("DeleteMachine %d: %v, want %v", i, err, want)
		}
		if want != codes.OK {
			if got := p.state(); got != statePending {
				t.Errorf("after DeleteMachine %d the machine is %v, want PENDING", i, got)
			}
		}
	}
}
