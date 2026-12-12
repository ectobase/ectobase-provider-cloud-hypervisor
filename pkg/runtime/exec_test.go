// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
)

// execErr opens a console for ref and returns its first answer's error.
func (h *host) execErr(t *testing.T, ref *machinev1alpha1.MachineRef) error {
	t.Helper()
	stream, err := h.client.Exec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ExecRequest{Input: &machinev1alpha1.ExecRequest_Start{Start: &machinev1alpha1.ExecStart{Ref: ref}}}); err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	return err
}

func TestExec(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	ignition := "#cloud-config\nhostname: exec\n"
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(ignition, guestVolume(t)))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))

	// The console replays the boot, and runs commands.
	sum := sha256.Sum256([]byte(ignition))
	con := h.exec(t, r)
	con.WaitFor(t, "ECTOBASE-USERDATA "+hex.EncodeToString(sum[:]), 60*time.Second)
	guestHas(t, con, "echo EXEC-$((6*7))", "EXEC-42")

	// One session per machine.
	if err := h.execErr(t, r); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a second session: %v, want FailedPrecondition", err)
	}

	// The session follows the VM across a power cycle.
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	con.WaitFor(t, "ECTOBASE-POWEROFF", 30*time.Second)
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_ON}); err != nil {
		t.Fatal(err)
	}
	afterOff := func() string { o := con.Output(); return o[strings.LastIndex(o, "ECTOBASE-POWEROFF"):] }
	if out := chtest.WaitOutput(t, afterOff, "ECTOBASE-PWRBTN", 60*time.Second); !strings.Contains(out, "ECTOBASE-GUEST-UP") {
		t.Fatalf("no second boot on the console:\n%s", out)
	}

	// Exec is epoch-checked; an unknown machine is NotFound.
	h.create(t, ref(unique("m"), r.MachineId, 2), active, spec(""))
	if err := h.execErr(t, r); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Fatalf("Exec of a superseded machine: %v, want STALE_EPOCH", err)
	}
	if err := h.execErr(t, ref(unique("m"), unique("machine"), 1)); status.Code(err) != codes.NotFound {
		t.Fatalf("Exec of an unknown machine: %v, want NotFound", err)
	}
}

// DeleteMachine ends the machine's console session, which would otherwise
// redial the removed socket and hold the machine's slot.
func TestDeleteEndsTheSession(t *testing.T) {
	h := newHost(t, nil)
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	stream, err := h.client.Exec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ExecRequest{Input: &machinev1alpha1.ExecRequest_Start{Start: &machinev1alpha1.ExecStart{Ref: r}}}); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				ended <- err
				return
			}
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !h.srv.sessionOpen(r.Id) {
		if time.Now().After(deadline) {
			t.Fatal("the session never opened")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := h.client.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if status.Code(err) != codes.NotFound {
			t.Fatalf("the session ended with %v, want NotFound", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session outlived DeleteMachine")
	}
	// The slot is free again.
	release, ok := h.srv.sessions.Acquire(r.Id)
	if !ok {
		t.Fatal("the deleted machine still holds its console slot")
	}
	release()
}

// sessionOpen reports whether machine id has a console session.
func (s *Server) sessionOpen(id string) bool {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	_, ok := s.execs[id]
	return ok
}
