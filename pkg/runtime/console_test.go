// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/console"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// consoleErr opens a console for ref and returns its first answer's error.
func (h *host) consoleErr(t *testing.T, ref *machinev1alpha1.MachineRef) error {
	t.Helper()
	stream, err := h.client.Console(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Start{Start: &machinev1alpha1.ConsoleStart{Ref: ref}}}); err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	return err
}

func TestConsole(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	userData := "#cloud-config\nhostname: console\n"
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(userData, guestVolume(t)))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))

	// The console replays the boot, and runs commands.
	sum := sha256.Sum256([]byte(userData))
	con := h.console(t, r)
	con.WaitFor(t, "ECTOBASE-USERDATA "+hex.EncodeToString(sum[:]), 60*time.Second)
	guestHas(t, con, "echo CONSOLE-$((6*7))", "CONSOLE-42")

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

	// It is epoch-checked; an unknown machine is NotFound.
	h.create(t, ref(unique("m"), r.MachineId, 2), active, spec(""))
	if err := h.consoleErr(t, r); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Fatalf("Console of a superseded machine: %v, want STALE_EPOCH", err)
	}
	if err := h.consoleErr(t, ref(unique("m"), unique("machine"), 1)); status.Code(err) != codes.NotFound {
		t.Fatalf("Console of an unknown machine: %v, want NotFound", err)
	}
}

// A console session ends with the epoch of its machine and not before, whatever
// a migration comes to. The call that ends it returns only when no input of the
// session can reach the VMM any more.
func TestConsoleFollowsTheEpoch(t *testing.T) {
	const id, machineID = "m-1", "machine-1"
	create := func(id string, mode subject.Mode) func(*testing.T, *Server) {
		return func(t *testing.T, s *Server) {
			if err := s.withSubject(machineID, func(tr *subject.Tracker) error { return tr.Acquire(machineID, id, 2, mode) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	send := func(o outcome) func(*testing.T, *Server) {
		return func(_ *testing.T, s *Server) { s.applySend(id, o) }
	}
	for name, tc := range map[string]struct {
		cancelled bool // CancelMigration came first
		do        func(*testing.T, *Server)
		stays     bool
	}{
		"a newer epoch":                  {do: create("m-2", subject.Active)},
		"a target of this host is there": {do: create("m-2", subject.MigrationTarget), stays: true},
		"a target of this host is promoted": {do: func(t *testing.T, s *Server) {
			create("m-2", subject.MigrationTarget)(t, s)
			if err := s.withSubject(machineID, func(tr *subject.Tracker) error { return tr.Promote(machineID, 2) }); err != nil {
				t.Fatal(err)
			}
		}},
		"a migration SUCCEEDED":     {do: send(outcome{phase: phaseSucceeded})},
		"a migration FAILED":        {do: send(outcome{phase: phaseFailed}), stays: true},
		"a migration is RUNNING":    {do: send(outcome{message: msgUnanswered}), stays: true},
		"a migration was CANCELLED": {cancelled: true, do: send(outcome{phase: phaseFailed, cancellable: true}), stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := vmstate.Open(chtest.ShortDir(t, "ce-"))
			if err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store, log: slog.New(slog.DiscardHandler), locks: map[string]*machineLock{}, consoles: map[string]*consoleSession{}, paces: map[string]*console.Pace{}, tracker: subject.NewTracker(subject.NodeTier)}
			if err := s.tracker.Acquire(machineID, id, 1, subject.Active); err != nil {
				t.Fatal(err)
			}
			if err := store.Save(&vmstate.Record{Ref: vmstate.Ref{ID: id, MachineID: machineID, Epoch: 1}, Mode: subject.Active,
				Migration: &vmstate.Migration{Phase: phaseRunning, CancelRequested: tc.cancelled}}); err != nil {
				t.Fatal(err)
			}
			r := ref(id, machineID, 1)
			ctx, c, err := s.openConsole(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			var stopped atomic.Bool
			go func() {
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond)
				stopped.Store(true)
				close(c.stopped)
			}()
			tc.do(t, s)
			if tc.stays {
				if ctx.Err() != nil {
					t.Fatalf("the session ended: %v", context.Cause(ctx))
				}
				c.end(nil)
				return
			}
			if !stopped.Load() {
				t.Fatal("the call returned before the session had stopped")
			}
			if err := context.Cause(ctx); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
				t.Fatalf("the session ended with %v, want STALE_EPOCH", err)
			}
			if _, _, err := s.openConsole(t.Context(), r); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
				t.Fatalf("a new session: %v, want STALE_EPOCH", err)
			}
		})
	}
}

// A caller that does not read never holds up the guest: the VMM gets rid of all
// that the guest prints, and the caller finds the newest of it later.
func TestConsoleOfACallerThatDoesNotRead(t *testing.T) {
	store, err := vmstate.Open(chtest.ShortDir(t, "cr-"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, log: slog.New(slog.DiscardHandler), locks: map[string]*machineLock{}, consoles: map[string]*consoleSession{}, paces: map[string]*console.Pace{}, tracker: subject.NewTracker(subject.NodeTier)}
	r := ref("m-1", "machine-1", 1)
	if err := s.tracker.Acquire(r.MachineId, r.Id, 1, subject.Active); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&vmstate.Record{Ref: vmstate.Ref{ID: r.Id, MachineID: r.MachineId, Epoch: 1}, Mode: subject.Active}); err != nil {
		t.Fatal(err)
	}
	vmm, err := net.Listen("unix", filepath.Join(store.Dir(r.Id), serialSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = vmm.Close() }()
	printed := make(chan error, 1)
	go func() {
		c, err := vmm.Accept()
		if err != nil {
			printed <- err
			return
		}
		defer func() { _ = c.Close() }()
		_, err = c.Write(append(bytes.Repeat([]byte("x"), 16<<20), "THE END"...))
		printed <- err
		_, _ = io.Copy(io.Discard, c)
	}()

	ln, err := net.Listen("unix", filepath.Join(store.Dir(r.Id), "eri.sock"))
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	machinev1alpha1.RegisterMachineRuntimeServer(g, s)
	go func() { _ = g.Serve(ln) }()
	defer g.Stop()
	conn, err := grpc.NewClient("unix:"+ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := machinev1alpha1.NewMachineRuntimeClient(conn).Console(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Start{Start: &machinev1alpha1.ConsoleStart{Ref: r}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-printed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the guest waits for the caller")
	}
	for out := ""; !strings.HasSuffix(out, "THE END"); {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		out = out[max(0, len(out)-10):] + string(resp.GetStdout())
	}
	// The session ends with the epoch as any other.
	if err := s.withSubject(r.MachineId, func(tr *subject.Tracker) error { return tr.Acquire(r.MachineId, "m-2", 2, subject.Active) }); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Fatalf("the session ended with %v, want STALE_EPOCH", err)
	}
}

// 1 MiB that is sent at once reaches the guest in full, and the VM lives: the
// VMM of this version would die of it without the pace.
func TestConsoleTakesALargeInput(t *testing.T) {
	h := newHost(t, nil)
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("#cloud-config\n# ectobase-echo\n", guestVolume(t)))
	con := h.console(t, r)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	time.Sleep(time.Second) // the terminal gets raw right after
	before := len(con.Output())
	// 16 bytes a line, each another one.
	var in strings.Builder
	for i := range 1 << 16 {
		fmt.Fprintf(&in, "line %010d ", i)
	}
	if err := con.stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Stdin{Stdin: []byte(in.String())}}); err != nil {
		t.Fatal(err)
	}
	con.WaitFor(t, fmt.Sprintf("line %010d ", 1<<16-1), 2*time.Minute)
	if out := con.Output()[before:]; !strings.Contains(out, in.String()) {
		t.Fatalf("the guest did not get all of the input: %d bytes came back of %d", len(out), in.Len())
	}
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
}
