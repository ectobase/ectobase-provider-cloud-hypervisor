// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

const active = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE

// guestVolume is a copy of the test guest as the boot volume, on a
// block_path.
func guestVolume(t *testing.T) *machinev1alpha1.Volume {
	t.Helper()
	path := filepath.Join(chtest.ShortDir(t, "disk-"), "boot.raw")
	chtest.CopyGuest(t, chtest.Require(t), path)
	return blockVolume("root", path)
}

func names[T interface{ GetName() string }](xs []T) []string {
	var out []string
	for _, x := range xs {
		out = append(out, x.GetName())
	}
	return out
}

func TestLifecycle(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	userData := "#cloud-config\nhostname: lifecycle\n"
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(userData, guestVolume(t)))
	m := h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if m.GetPower() != machinev1alpha1.Power_POWER_ON || m.GetMode() != active {
		t.Fatalf("machine %v", m)
	}

	// The guest read its user data from the config disk.
	sum := sha256.Sum256([]byte(userData))
	con := h.serial(t, r.Id)
	con.WaitFor(t, "ECTOBASE-USERDATA "+hex.EncodeToString(sum[:]), 60*time.Second)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)

	// Power off: the guest takes the ACPI power button; the VMM stays.
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	m = h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if m.GetPower() != machinev1alpha1.Power_POWER_OFF {
		t.Fatalf("observed power %v", m.GetPower())
	}
	con.WaitFor(t, "ECTOBASE-POWEROFF", 30*time.Second)
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Running {
		t.Fatalf("the VMM's unit is %v after POWER_OFF", st.State)
	}
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_ON}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "RUNNING again", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	// The serial socket closed with the VM; a new connection sees the boot.
	h.serial(t, r.Id).WaitFor(t, "ECTOBASE-GUEST-UP", 60*time.Second)

	// Delete: the unit and the directory go.
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetMachine after Delete: %v", err)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Unknown {
		t.Fatalf("the unit is %v after Delete", st.State)
	}
}

func TestPowerOffWithoutAGuestStopsAfterTheTimeout(t *testing.T) {
	h := newHost(t, nil)
	// No disk: the firmware ignores the power button.
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if _, err := h.client.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
}

// The computelet repeats POWER_OFF on every resync: a repeat does not restart
// the graceful timer, so the VM stops at the first deadline.
func TestRepeatedPowerOffKeepsTheFirstDeadline(t *testing.T) {
	h := newHost(t, nil)
	// No disk: the firmware ignores the power button.
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	first := time.Now()
	deadline := first.Add(h.cfg.GracefulStopTimeout + 2*time.Second)
	for {
		if _, err := h.client.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
			t.Fatal(err)
		}
		resp, err := h.client.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: r.Id})
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetMachine().GetState() == machinev1alpha1.MachineState_MACHINE_STATE_STOPPED {
			t.Logf("stopped after %v", time.Since(first))
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %v %v after the first POWER_OFF", resp.GetMachine().GetState(), time.Since(first))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestRestartReadoptsTheVMs(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", guestVolume(t)))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	h.serial(t, r.Id).WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)

	// A unit without a record (a VM this provider forgot) is killed. One
	// without this state directory's stamp (another daemon's, or an earlier
	// version's) is left.
	stray, foreign := unique("stray"), unique("foreign")
	if err := h.cfg.Launcher.Start(ctx, stray, launcher.Spec{Argv: argv(h.env.CloudHypervisor), Dir: chtest.ShortDir(t, "stray-"), Stamp: h.cfg.StateDir}); err != nil {
		t.Fatal(err)
	}
	if err := h.cfg.Launcher.Start(ctx, foreign, launcher.Spec{Argv: argv(h.env.CloudHypervisor), Dir: chtest.ShortDir(t, "stray-")}); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	h.wait(t, r.Id, "RUNNING after the restart", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if st, _ := h.cfg.Launcher.Status(ctx, stray); st.State != launcher.Unknown {
		t.Fatalf("the stray unit is %v", st.State)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, foreign); st.State != launcher.Running {
		t.Fatalf("the unstamped unit is %v", st.State)
	}
	// The same VM: still running the guest that booted before.
	guestHas(t, h.serial(t, r.Id), "echo READOPTED-$((40+2))", "READOPTED-42")
	// A stop that a restart interrupts finishes after it, at the deadline
	// its POWER_OFF set: a machine without a disk ignores the power button,
	// so only vm.shutdown stops it.
	deaf := ref(unique("m"), unique("machine"), 1)
	h.create(t, deaf, active, spec(""))
	h.wait(t, deaf.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	off := time.Now()
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: deaf, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(h.cfg.GracefulStopTimeout / 2)
	// The restart comes within the graceful timeout: the guest still runs,
	// and only adopt's stop, at the persisted deadline, stops it.
	if m := h.wait(t, deaf.Id, "RUNNING", func(*machinev1alpha1.Machine) bool { return true }); m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("the machine without a guest is %v before the restart, want RUNNING: it ignores the power button", m.GetState())
	}
	h.restart(t)
	if took := time.Since(off); took >= h.cfg.GracefulStopTimeout {
		t.Fatalf("the restart took until %v after the POWER_OFF, past the graceful timeout", took)
	}
	h.wait(t, deaf.Id, "STOPPED after the restart", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if took := time.Since(off); took > h.cfg.GracefulStopTimeout+time.Second {
		t.Fatalf("stopped %v after the POWER_OFF: the restart gave the stop a new graceful timeout", took)
	}

	// The tombstones survive a restart.
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	_, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: spec("")})
	if eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("re-Create of a deleted machine after a restart: %v, want CONFLICT", err)
	}
}

// logBuffer collects a server's log.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTheVMMDyingIsTerminated(t *testing.T) {
	h := newHost(t, nil)
	logs := &logBuffer{}
	h.cfg.Log = slog.New(slog.NewTextHandler(logs, nil))
	h.restart(t)
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	// SIGKILL to the VMM alone: the unit stays, Exited (RemainAfterExit).
	ping, err := h.srv.client(r.Id).Ping(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(int(ping.Pid), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	if st, err := h.cfg.Launcher.Status(t.Context(), r.Id); err != nil || st.State != launcher.Exited || st.Signal != int(syscall.SIGKILL) {
		t.Fatalf("the unit: %+v, %v; want Exited by SIGKILL", st, err)
	}
	// The provider never restarts it; a repeated Create returns it as is.
	if _, err := h.client.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: spec("")}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "still TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	// POWER_ON cannot bring it back: FAILED_PRECONDITION, saying why, and
	// nothing changes. POWER_OFF is what it is already.
	_, err = h.client.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_ON})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "TERMINATED") {
		t.Fatalf("POWER_ON of a TERMINATED machine: %v, want FAILED_PRECONDITION", err)
	}
	if _, err := h.client.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatalf("POWER_OFF of a TERMINATED machine: %v", err)
	}
	h.wait(t, r.Id, "still TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	// Its end is logged, once.
	if n := strings.Count(logs.String(), "signal=9"); n != 1 {
		t.Fatalf("the VMM's end logged %d times, want once:\n%s", n, logs)
	}
	// A restarted server logs it once again, when it adopts the machine.
	h.restart(t)
	h.wait(t, r.Id, "TERMINATED after the restart", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
	if n := strings.Count(logs.String(), "signal=9"); n != 2 {
		t.Fatalf("the VMM's end logged %d times over two servers, want twice:\n%s", n, logs)
	}
}

func TestCreateResumesAfterACrash(t *testing.T) {
	h := newHost(t, nil)
	// Each crash point leaves a record and the holder acquired, and the
	// steps before it done; a repeated Create resumes from there.
	for _, tt := range []struct {
		name string
		// crash does what realize did before the crash.
		crash func(t *testing.T, rec *vmstate.Record, s *machinev1alpha1.MachineSpec)
	}{
		{"after the unit started", func(t *testing.T, rec *vmstate.Record, s *machinev1alpha1.MachineSpec) {
			if err := h.srv.startUnit(t.Context(), rec.Ref.ID, s); err != nil {
				t.Fatal(err)
			}
		}},
		{"after vm.create", func(t *testing.T, rec *vmstate.Record, s *machinev1alpha1.MachineSpec) {
			if err := h.srv.prepareDir(t.Context(), rec, s); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.startUnit(t.Context(), rec.Ref.ID, s); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.client(rec.Ref.ID).Create(t.Context(), vmConfig(s)); err != nil {
				t.Fatal(err)
			}
		}},
		{"after one of the nets", func(t *testing.T, rec *vmstate.Record, s *machinev1alpha1.MachineSpec) {
			if err := h.srv.prepareDir(t.Context(), rec, s); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.startUnit(t.Context(), rec.Ref.ID, s); err != nil {
				t.Fatal(err)
			}
			c := h.srv.client(rec.Ref.ID)
			if err := c.Create(t.Context(), vmConfig(s)); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.addNet(t.Context(), c, s.GetInterfaces()[0]); err != nil {
				t.Fatal(err)
			}
		}},
		{"after Created, before vm.boot", func(t *testing.T, rec *vmstate.Record, s *machinev1alpha1.MachineSpec) {
			// realize without the boot: as for POWER_OFF.
			off := proto.CloneOf(s)
			off.Power = machinev1alpha1.Power_POWER_OFF
			if err := rec.SetMachineSpec(off); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.realize(t.Context(), rec); err != nil {
				t.Fatal(err)
			}
			if err := rec.SetMachineSpec(s); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.store.Save(rec); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			r := ref(unique("m"), unique("machine"), 1)
			s := spec("")
			s.Interfaces = []*machinev1alpha1.Interface{tapInterface("eth0"), tapInterface("eth1")}
			s.Interfaces[1].Mac = "52:54:00:12:34:57"
			rec := &vmstate.Record{Ref: vmstate.Ref{ID: r.Id, MachineID: r.MachineId, Epoch: 1}, Mode: subject.Active}
			if err := rec.SetMachineSpec(s); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.store.Save(rec); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.withSubject(r.MachineId, func(tr *subject.Tracker) error { return tr.Acquire(r.MachineId, r.Id, 1, subject.Active) }); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = h.client.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: r})
			})
			tt.crash(t, rec, s)
			if !rec.Created {
				if m := h.wait(t, r.Id, "PENDING", isState(machinev1alpha1.MachineState_MACHINE_STATE_PENDING)); m.GetPower() != machinev1alpha1.Power_POWER_UNSPECIFIED {
					t.Fatalf("a pending machine's power: %v", m.GetPower())
				}
			}
			h.create(t, r, active, s)
			h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
			info, err := h.srv.client(r.Id).Info(ctx)
			if err != nil || info.Net(interfaceID("eth0")) == nil || info.Net(interfaceID("eth1")) == nil {
				t.Fatalf("the VMM's nets: %+v, %v", info, err)
			}
		})
	}
}

func TestCreateRefuses(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	connection := &machinev1alpha1.Volume{Name: "v", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_Connection{Connection: &corev1alpha1.VolumeConnection{Driver: "ceph-rbd"}}}}
	encrypted := &machinev1alpha1.Volume{Name: "v", Encryption: &corev1alpha1.AtRestKey{KeyId: "k"}, Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: "/dev/null"}}}
	vf := spec("")
	vf.Interfaces = []*machinev1alpha1.Interface{{Name: "eth0", Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_Vf{Vf: &corev1alpha1.PCIDevice{Address: "0000:3b:00.2"}}}}}
	noPower := spec("")
	noPower.Power = machinev1alpha1.Power_POWER_UNSPECIFIED
	for _, tt := range []struct {
		name   string
		spec   *machinev1alpha1.MachineSpec
		code   codes.Code
		reason string
	}{
		{"a connection", spec("", connection), codes.FailedPrecondition, eristatus.ReasonUnsupported},
		{"encryption", spec("", encrypted), codes.FailedPrecondition, eristatus.ReasonUnsupported},
		{"a VF", vf, codes.FailedPrecondition, eristatus.ReasonUnsupported},
		{"too much user data", spec(strings.Repeat("x", 1<<20+1)), codes.InvalidArgument, ""},
		{"no power", noPower, codes.InvalidArgument, ""},
	} {
		_, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: ref(unique("m"), unique("machine"), 1), Mode: active, Spec: tt.spec})
		if status.Code(err) != tt.code || eristatus.Reason(err) != tt.reason {
			t.Errorf("%s: %v, want %v %q", tt.name, err, tt.code, tt.reason)
		}
	}
	// Another machine_id for an existing id, and other resources, are
	// CONFLICT.
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	other := ref(r.Id, unique("machine"), 1)
	if _, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: other, Mode: active, Spec: spec("")}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Errorf("another machine_id: %v, want CONFLICT", err)
	}
	bigger := spec("")
	bigger.Resources.MemoryBytes *= 2
	if _, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: bigger}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Errorf("other resources: %v, want CONFLICT", err)
	}
	// Other user data is not looked at.
	for _, data := range []string{"#cloud-config\n", strings.Repeat("x", 1<<20+1)} {
		if _, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: spec(data)}); err != nil {
			t.Errorf("a repeat with %d bytes of user data: %v", len(data), err)
		}
	}
}

// failingKill is a launcher whose Kill fails while fail is set.
type failingKill struct {
	launcher.Launcher
	fail atomic.Bool
}

func (f *failingKill) Kill(ctx context.Context, id string) error {
	if f.fail.Load() {
		return errors.New("kill failed")
	}
	return f.Launcher.Kill(ctx, id)
}

// Delete releases the holder before it kills the VM: a Delete that fails
// midway has tombstoned the holder already, so nothing acts under it
// again. A repeated Delete finishes.
func TestDeleteReleasesFirst(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	fk := &failingKill{Launcher: h.cfg.Launcher}
	h.cfg.Launcher = fk
	h.restart(t)
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))

	fk.fail.Store(true)
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); status.Code(err) != codes.Unavailable {
		t.Fatalf("DeleteMachine with a failing kill: %v, want Unavailable", err)
	}
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); status.Code(err) != codes.NotFound {
		t.Fatalf("UpdatePower after a failed Delete: %v, want NotFound: the holder is released", err)
	}
	fk.fail.Store(false)
	for range 2 {
		if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Unknown {
		t.Fatalf("the unit is %v after Delete", st.State)
	}
	if _, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetMachine after Delete: %v", err)
	}
}

// mapSizes are the sizes of the server's per-machine maps.
func (s *Server) mapSizes() map[string]int {
	s.locksMu.Lock()
	locks := len(s.locks)
	s.locksMu.Unlock()
	s.bgMu.Lock()
	bg := len(s.bg)
	s.bgMu.Unlock()
	s.exitedMu.Lock()
	exited := len(s.exited)
	s.exitedMu.Unlock()
	s.mu.Lock()
	consoles, paces := len(s.consoles), len(s.paces)
	s.mu.Unlock()
	return map[string]int{"locks": locks, "bg": bg, "exited": exited, "consoles": consoles, "paces": paces}
}

// The server keeps nothing in memory for a deleted machine, nor for a call
// with an invalid id: its maps do not grow across create/delete cycles.
func TestDeletePrunesTheMaps(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	before := h.srv.mapSizes()
	for range 2 {
		// A machine with a stop in progress (no disk: the firmware ignores
		// the power button), a console session and an ended VMM.
		r := ref(unique("m"), unique("machine"), 1)
		h.create(t, r, active, spec(""))
		h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
		h.console(t, r)
		if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
			t.Fatal(err)
		}
		dead := ref(unique("m"), unique("machine"), 1)
		h.create(t, dead, active, spec(""))
		h.wait(t, dead.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
		ping, err := h.srv.client(dead.Id).Ping(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(int(ping.Pid), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		h.wait(t, dead.Id, "TERMINATED", isState(machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED))
		tgt := ref(unique("m"), unique("machine"), 1)
		h.create(t, tgt, corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET, spec(""))
		for _, d := range []*machinev1alpha1.MachineRef{r, dead, tgt} {
			if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: d}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Calls with invalid ids are refused before they take a lock.
	bad := ref("../"+unique("bad"), unique("machine"), 1)
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: bad, Power: machinev1alpha1.Power_POWER_ON}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdatePower of an invalid id: %v, want InvalidArgument", err)
	}
	if err := h.consoleErr(t, bad); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Console of an invalid id: %v, want InvalidArgument", err)
	}
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: bad, AttemptId: unique("attempt")}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("PrepareMigration of an invalid id: %v, want InvalidArgument", err)
	}
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: bad, TargetEndpoint: "x", AttemptId: unique("attempt")}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Migrate of an invalid id: %v, want InvalidArgument", err)
	}
	if _, err := h.client.CancelMigration(ctx, &machinev1alpha1.CancelMigrationRequest{Ref: bad, AttemptId: "a1", TargetEndpoint: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CancelMigration of an invalid id: %v, want InvalidArgument", err)
	}
	// The sessions and stops end asynchronously.
	deadline := time.Now().Add(10 * time.Second)
	for {
		after := h.srv.mapSizes()
		if maps.Equal(after, before) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the maps grew across create/delete cycles: %v, before %v", after, before)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A record that does not load is logged and skipped: the server starts,
// adopts the other machines, and leaves that machine's VM running.
func TestRestartSkipsACorruptRecord(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	good := ref(unique("m"), unique("machine"), 1)
	h.create(t, good, active, spec(""))
	bad := ref(unique("m"), unique("machine"), 1)
	h.create(t, bad, active, spec(""))
	h.wait(t, good.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	h.wait(t, bad.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if err := os.WriteFile(filepath.Join(h.cfg.StateDir, "vm", bad.Id, "state.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	h.cfg.Log = slog.New(slog.NewTextHandler(logs, nil))
	h.restart(t)
	h.wait(t, good.Id, "RUNNING after the restart", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	if !strings.Contains(logs.String(), bad.Id) {
		t.Fatalf("the corrupt record is not logged:\n%s", logs)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, bad.Id); st.State != launcher.Running {
		t.Fatalf("the VM of the corrupt record is %v, want it left running", st.State)
	}
	if _, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: bad.Id}); status.Code(err) != codes.Unavailable {
		t.Fatalf("GetMachine of the corrupt record: %v, want Unavailable", err)
	}
}

// copyFile copies src to dst.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestTheFirmwareMoves: the VM config names the firmware through the
// machine's own link, which a restarted server points at its --firmware.
// The firmware the VM booted from may go (a new store path, the old one
// collected): the guest reboots from the new one.
func TestTheFirmwareMoves(t *testing.T) {
	h := newHost(t, nil)
	old := filepath.Join(chtest.ShortDir(t, "fw-"), "CLOUDHV.fd")
	copyFile(t, h.env.Firmware, old)
	h.cfg.Firmware = old
	h.restart(t)
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", guestVolume(t)))
	con := h.serial(t, r.Id)
	con.WaitFor(t, "ECTOBASE-GUEST-UP", 60*time.Second)
	info, err := h.srv.client(r.Id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if fw := info.Config.Payload.Firmware; filepath.IsAbs(fw) {
		t.Fatalf("the VM config names the firmware %q, an absolute path", fw)
	}

	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	h.cfg.Firmware = filepath.Join(chtest.ShortDir(t, "fw-"), "CLOUDHV.fd")
	copyFile(t, h.env.Firmware, h.cfg.Firmware)
	h.restart(t)
	guestHas(t, con, "echo up-$((1+1))", "up-2")
	con.Send(t, "reboot -f")
	con.WaitFor(t, "reboot: Restarting system", 30*time.Second)
	// The VMM reboots the VM: the firmware again, a new serial buffer.
	h.serial(t, r.Id).WaitFor(t, "ECTOBASE-GUEST-UP", 60*time.Second)
	h.wait(t, r.Id, "RUNNING after the reboot", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
}
