// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// TestVcpusAfterSend: what the event monitor says of the vCPUs after a send
// that handed nothing over. Anything it does not say clearly is unknown.
func TestVcpusAfterSend(t *testing.T) {
	const (
		starting  = "migration-starting"
		failed    = chapi.EventMigrationFailed
		cancelled = chapi.EventMigrationCancelled
		pausing   = chapi.EventPausing
		paused    = chapi.EventPaused
		resuming  = chapi.EventResuming
		resumed   = chapi.EventResumed
	)
	for _, tt := range []struct {
		name   string
		events []string // after the "booted" before the send
		want   vcpus
	}{
		{"no send, nothing since", nil, vcpusRun},
		{"failed before its pause", []string{starting, failed}, vcpusRun},
		{"its pause failed", []string{starting, pausing, failed}, vcpusStand},
		{"its pause failed, a cancel requested", []string{starting, pausing, cancelled}, vcpusStand},
		{"a further pause runs, or failed", []string{starting, pausing, failed, pausing, pausing}, vcpusStand},
		{"a further pause succeeded", []string{starting, pausing, failed, pausing, paused}, vcpusPaused},
		{"its resume began", []string{starting, pausing, failed, pausing, paused, resuming}, vcpusPaused},
		{"it was resumed", []string{starting, pausing, failed, pausing, paused, resuming, resumed}, vcpusRun},
		{"failed after its pause, resumed by the VMM", []string{starting, pausing, paused, failed, resuming, resumed}, vcpusRun},
		{"failed after its pause, not resumed yet", []string{starting, pausing, paused, failed}, vcpusUnknown},
		{"shut down after", []string{starting, pausing, failed, pausing, "shutdown"}, vcpusGone},
		{"booted again after", []string{starting, pausing, failed, "shutdown", "booting", "booted"}, vcpusRun},
		{"no word on the send's end", []string{starting, pausing}, vcpusUnknown},
		{"no word on the send's end nor its pause", []string{starting}, vcpusUnknown},
		{"a pause without a send", []string{pausing}, vcpusUnknown},
		{"a pause after a send that did not get to its own", []string{starting, failed, pausing}, vcpusUnknown},
		{"finished", []string{starting, pausing, paused, "migration-finished"}, vcpusUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ev := []chapi.Event{{Event: "booted"}}
			for i, e := range tt.events {
				ev = append(ev, chapi.Event{Event: e, Timestamp: chapi.Timestamp{Secs: uint64(10 + i)}})
			}
			got, since := vcpusAfterSend(ev, 1, false)
			if got != tt.want {
				t.Fatalf("%v, want %v", got, tt.want)
			}
			if got == vcpusStand && since.Secs != 11 {
				t.Fatalf("since %ds, want the send's own pause (11s)", since.Secs)
			}
		})
	}
	if got, _ := vcpusAfterSend(nil, 1, false); got != vcpusUnknown {
		t.Fatalf("a file that lost its events: %v, want unknown", got)
	}
	// The file was lost, and a later event began a new one.
	if got, _ := vcpusAfterSend([]chapi.Event{{Event: chapi.EventPausing}}, 1, true); got != vcpusUnknown {
		t.Fatalf("a file without the send that is known to have started: %v, want unknown", got)
	}
}

// standingVMM is a VMM as cloud-hypervisor 55 behaves around a pause whose
// disks do not answer: vm.pause fails and leaves the VM Running, vm.resume
// is refused unless it is Paused, and vm.shutdown hangs on dead disks.
type standingVMM struct {
	path string // the event monitor's file
	srv  *http.Server

	mu                         sync.Mutex
	state                      string
	diskAnswers                bool
	hangs                      bool          // vm.shutdown does not answer
	deaf                       bool          // the guest ignores the power button
	locked                     bool          // vm.boot fails at the lock of a disk
	owned                      bool          // the VM of a vm.boot that failed late
	dead                       chan struct{} // not nil: a vm.boot hangs in the kernel until it is closed
	busy                       chan struct{} // dead, once a vm.boot hangs: no call is answered
	onPaused                   func()        // called, without mu, before vm.pause's success is answered
	pauses, resumes, shutdowns int
	calledInOrder              []string // of button, resume, shutdown and boot
}

func (v *standingVMM) event(names ...string) {
	f, err := os.OpenFile(v.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer func() { _ = f.Close() }()
	for _, n := range names {
		_, _ = fmt.Fprintf(f, "{\"timestamp\":{\"secs\":1,\"nanos\":0},\"source\":\"vm\",\"event\":%q}\n", n)
	}
}

func (v *standingVMM) serve(t *testing.T, dir string) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(dir, apiSocket))
	if err != nil {
		t.Fatal(err)
	}
	refuse := func(w http.ResponseWriter, why string) { http.Error(w, `["`+why+`"]`, http.StatusInternalServerError) }
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v1/vm.cancel-migration", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `["There is no ongoing migration"]`, http.StatusConflict)
	})
	mux.HandleFunc("GET /api/v1/vm.info", func(w http.ResponseWriter, _ *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"config":{},"state":%q}`, v.state)
	})
	mux.HandleFunc("PUT /api/v1/vm.pause", func(w http.ResponseWriter, _ *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.pauses++
		if v.state != chapi.StateRunning {
			refuse(w, "Invalid transition")
			return
		}
		v.event(chapi.EventPausing)
		if !v.diskAnswers {
			refuse(w, "timed out draining block requests")
			return
		}
		v.state = chapi.StatePaused
		v.event(chapi.EventPaused)
		if v.onPaused != nil {
			v.mu.Unlock()
			v.onPaused()
			v.mu.Lock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.resume", func(w http.ResponseWriter, _ *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.resumes++
		v.calledInOrder = append(v.calledInOrder, "resume")
		if v.state != chapi.StatePaused {
			refuse(w, "Invalid transition")
			return
		}
		v.state = chapi.StateRunning
		v.event(chapi.EventResuming, chapi.EventResumed)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.power-button", func(w http.ResponseWriter, _ *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.calledInOrder = append(v.calledInOrder, "button")
		if v.resumes > 0 && !v.deaf { // the guest runs, and shuts itself down
			v.state = chapi.StateCreated
			v.event("shutdown")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/vmm.ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"version":"55.0.0"}`) })
	mux.HandleFunc("PUT /api/v1/vm.boot", func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.calledInOrder = append(v.calledInOrder, "boot")
		if v.owned {
			refuse(w, "VM is already created")
			return
		}
		v.event("booting")
		if v.dead != nil {
			dead := v.dead
			v.busy = dead
			v.mu.Unlock()
			select {
			case <-dead:
			case <-r.Context().Done():
			}
			v.mu.Lock()
			return
		}
		if v.locked {
			v.owned = true
			refuse(w, "The file is already locked")
			return
		}
		v.state = chapi.StateRunning
		v.event("booted")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.shutdown", func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.shutdowns++
		v.owned = false
		v.calledInOrder = append(v.calledInOrder, "shutdown")
		v.event("shutdown")
		hangs := v.hangs
		if !hangs {
			v.state = chapi.StateCreated
		}
		v.mu.Unlock()
		if hangs {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		busy := v.busy
		v.mu.Unlock()
		if busy != nil {
			select {
			case <-busy:
			case <-r.Context().Done():
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
	v.srv = &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go func() { _ = v.srv.Serve(ln) }()
	t.Cleanup(func() { _ = v.srv.Close() })
}

func (v *standingVMM) set(f func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f()
}

func (v *standingVMM) calls() (pauses, resumes, shutdowns int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pauses, v.resumes, v.shutdowns
}

// killUnits is a launcher whose killed units are gone, from the kill after
// the first fail ones on.
type killUnits struct {
	*fakeUnits
	fail *int
	vmm  *standingVMM
}

func (k killUnits) Kill(ctx context.Context, id string) error {
	_ = k.fakeUnits.Kill(ctx, id)
	k.mu.Lock()
	defer k.mu.Unlock()
	if *k.fail > 0 {
		*k.fail--
		return errors.New("the unit does not end")
	}
	k.st[id] = launcher.Status{}
	_ = k.vmm.srv.Close()
	return nil
}

// standing is a machine whose live migration's send failed in its pause,
// its relay ended without Complete.
type standing struct {
	t     *testing.T
	s     *Server
	store *vmstate.Store
	units killUnits
	vmm   *standingVMM
	ref   *machinev1alpha1.MachineRef
	// callTimeout bounds the VMM's calls; 0 is the default.
	callTimeout time.Duration
}

const standingID = "m-1"

func newStanding(t *testing.T, events ...string) *standing {
	t.Helper()
	b, bm, st, sb, sbm := unstickBackoff, unstickBackoffMax, shutdownTimeout, stopBackoff, stopBackoffMax
	unstickBackoff, unstickBackoffMax, shutdownTimeout = 10*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond
	stopBackoff, stopBackoffMax = unstickBackoff, unstickBackoffMax
	t.Cleanup(func() {
		unstickBackoff, unstickBackoffMax, shutdownTimeout, stopBackoff, stopBackoffMax = b, bm, st, sb, sbm
	})
	store, err := vmstate.Open(chtest.ShortDir(t, "ss-"))
	if err != nil {
		t.Fatal(err)
	}
	p := &standing{t: t, store: store, ref: ref(standingID, "machine-1", 1)}
	p.units = killUnits{fail: new(int), fakeUnits: &fakeUnits{st: map[string]launcher.Status{
		standingID: {State: launcher.Running}, launcher.RelayID(standingID): {State: launcher.Exited, ExitCode: 1}}}}
	rec := &vmstate.Record{Ref: vmstate.Ref{ID: standingID, MachineID: "machine-1", Epoch: 1}, Mode: subject.Active, Created: true, Booted: true,
		Migration: &vmstate.Migration{AttemptID: "attempt-1", Phase: phaseRunning, TargetEndpoint: "ch-migrate://h:1/t", EventsFrom: 1}}
	if err := rec.SetMachineSpec(spec("", blockVolume("boot", "/dev/null"))); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	p.vmm = &standingVMM{path: filepath.Join(store.Dir(standingID), eventsFile), state: chapi.StateRunning}
	p.units.vmm = p.vmm
	if events == nil {
		events = []string{"booted", eventMigrationStarting, chapi.EventPausing, chapi.EventMigrationFailed}
	}
	p.vmm.event(events...)
	p.vmm.serve(t, store.Dir(standingID))
	p.start()
	return p
}

// start starts a server on the state directory, as after a restart when one
// ran before.
func (p *standing) start() {
	ctx, cancel := context.WithCancel(context.Background())
	p.s = &Server{cfg: Config{Launcher: p.units, Firmware: "/dev/null", CallTimeout: p.callTimeout, GracefulStopTimeout: 100 * time.Millisecond}.withDefaults(), store: p.store, log: slog.New(slog.DiscardHandler),
		ctx: ctx, cancel: cancel, bg: map[string]*task{}, locks: map[string]*machineLock{}, clocks: map[string]time.Time{}, attempts: map[string]string{},
		exited: map[string]bool{}, tracker: subject.NewTracker(subject.NodeTier)}
	if err := p.s.tracker.Acquire("machine-1", standingID, 1, subject.Active); err != nil {
		p.t.Fatal(err)
	}
	s := p.s
	p.t.Cleanup(func() { s.cancel(); s.wg.Wait() })
	p.s.resume(ctx, p.rec())
}

func (p *standing) restart() { p.s.cancel(); p.s.wg.Wait(); p.start() }

func (p *standing) rec() *vmstate.Record {
	p.t.Helper()
	rec, err := p.store.Load(standingID)
	if err != nil {
		p.t.Fatal(err)
	}
	return rec
}

func (p *standing) await(what string, cond func(*vmstate.Record) bool) *vmstate.Record {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		rec := p.rec()
		if cond(rec) {
			return rec
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("waited for %s; the record: migration %+v, standstill %+v", what, rec.Migration, rec.Standstill)
		}
	}
}

// notHandedOver checks that the wire says of p's migration that it is over
// in phase want and that nothing was handed over: central then lets go of the
// target instead of waiting for the operator.
func (p *standing) notHandedOver(want machinev1alpha1.MigrationPhase) {
	p.t.Helper()
	m := p.s.observe(p.t.Context(), p.rec()).GetMigration()
	if m.GetPhase() != want || m.GetTransferStarted() {
		p.t.Errorf("the migration is %v, want %v without transfer_started", m, want)
	}
}

func stands(r *vmstate.Record) bool { return r.Standstill != nil }

func ended(phase string) func(*vmstate.Record) bool {
	return func(r *vmstate.Record) bool { return r.Migration.Phase == phase && r.Standstill == nil }
}

// tried waits until n further pauses failed.
func (p *standing) tried(n int) {
	p.t.Helper()
	before, _, _ := p.vmm.calls()
	p.await("further pauses", func(*vmstate.Record) bool { got, _, _ := p.vmm.calls(); return got >= before+n })
}

// TestAStandstillEnds: the migration of a guest that a failed send left
// standing still is FAILED at once, and its machine PAUSED. The VM is paused
// again and again, resumed once its disks answer, and RUNNING only then.
func TestAStandstillEnds(t *testing.T) {
	p := newStanding(t)
	rec := p.await("the standstill", stands)
	if rec.Migration.Phase != phaseFailed || !strings.Contains(rec.Migration.Message, "stands still since ") {
		t.Fatalf("the migration is %+v, want FAILED and why", rec.Migration)
	}
	p.tried(3)
	p.notHandedOver(phFailed)
	rec = p.rec()
	if m := p.s.observe(t.Context(), rec); m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_PAUSED || m.GetPower() != machinev1alpha1.Power_POWER_ON {
		t.Errorf("the machine is %v, power %v, want PAUSED and on", m.GetState(), m.GetPower())
	}
	for what, err := range map[string]error{
		"a hot-plug": refuseWhileMigrating(rec, "x"), "a migration": p.s.checkRunning(t.Context(), rec),
	} {
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: %v, want FAILED_PRECONDITION", what, err)
		}
	}
	if _, resumes, _ := p.vmm.calls(); resumes != 0 {
		t.Errorf("%d resumes before the disks answered", resumes)
	}
	p.vmm.set(func() { p.vmm.diskAnswers = true })
	rec = p.await("the guest going on", ended(phaseFailed))
	if !strings.Contains(rec.Migration.Message, "the guest runs again since ") {
		t.Errorf("message %q", rec.Migration.Message)
	}
	if m := p.s.observe(t.Context(), rec); m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
		t.Errorf("the machine is %v, want RUNNING", m.GetState())
	}
	if err := refuseWhileMigrating(rec, "x"); err != nil {
		t.Errorf("a hot-plug of the running guest: %v", err)
	}
	pauses, resumes, _ := p.vmm.calls()
	if resumes != 1 {
		t.Errorf("%d resumes", resumes)
	}
	// The guest runs: it is never paused again.
	time.Sleep(200 * time.Millisecond)
	if again, _, _ := p.vmm.calls(); again != pauses {
		t.Errorf("a running guest was paused")
	}
}

// TestAStandstillSurvivesARestart: a new process goes on from the record
// and the events, wherever the old one stopped.
func TestAStandstillSurvivesARestart(t *testing.T) {
	t.Run("before the first look", func(t *testing.T) {
		p := newStanding(t)
		p.restart()
		p.vmm.set(func() { p.vmm.diskAnswers = true })
		p.await("FAILED", ended(phaseFailed))
	})
	t.Run("between two pauses", func(t *testing.T) {
		p := newStanding(t)
		p.await("the standstill", stands)
		since := p.rec().Standstill.Since
		p.restart()
		p.notHandedOver(phFailed)
		p.tried(2)
		if got := p.rec().Standstill; got == nil || !got.Since.Equal(since) {
			t.Fatalf("the standstill is %+v after the restart, want since %v", got, since)
		}
		p.vmm.set(func() { p.vmm.diskAnswers = true })
		p.await("FAILED", ended(phaseFailed))
		p.notHandedOver(phFailed)
	})
	t.Run("between the pause and the resume", func(t *testing.T) {
		p := newStanding(t)
		p.await("the standstill", stands)
		p.s.cancel()
		p.s.wg.Wait()
		p.vmm.set(func() { p.vmm.state = chapi.StatePaused; p.vmm.event(chapi.EventPausing, chapi.EventPaused) })
		before, _, _ := p.vmm.calls()
		p.start()
		p.await("FAILED", ended(phaseFailed))
		if after, resumes, _ := p.vmm.calls(); after != before || resumes != 1 {
			t.Errorf("%d further pauses and %d resumes, want 0 and 1", after-before, resumes)
		}
	})
}

// TestADoubtLeavesTheGuestAlone: where it is not certain that the send never
// got as far as Complete, or not said whether the guest stands still, it is
// neither paused nor resumed, and the migration is not FAILED: a second
// running guest is worse than one that hangs. The same holds of the VM when
// the doubt comes only once the standstill is recorded.
func TestADoubtLeavesTheGuestAlone(t *testing.T) {
	starting, pausing, failed := eventMigrationStarting, chapi.EventPausing, chapi.EventMigrationFailed
	mark := func(name string) func(*standing) {
		return func(p *standing) {
			if err := os.WriteFile(filepath.Join(p.store.Dir(standingID), name), nil, 0o600); err != nil {
				p.t.Fatal(err)
			}
		}
	}
	for _, tt := range []struct {
		name   string
		events []string
		change func(*standing)
		phase  string
		// recorded: only once the record names the standstill.
		recorded bool
	}{
		{"the relay still runs", nil, func(p *standing) {
			p.units.mu.Lock()
			defer p.units.mu.Unlock()
			p.units.st[launcher.RelayID(standingID)] = launcher.Status{State: launcher.Running}
		}, phaseRunning, false},
		{"Complete was sent on", nil, mark(migration.ForwardedFile), phaseRunning, false},
		{"Complete was answered", nil, mark(migration.AckedFile), phaseSucceeded, false},
		{"the VMM is frozen", nil, func(p *standing) {
			p.units.mu.Lock()
			defer p.units.mu.Unlock()
			p.units.st[standingID] = launcher.Status{State: launcher.Running, Frozen: true}
		}, phaseRunning, true},
		{"the events lack the send's end", []string{"booted", starting, pausing}, nil, phaseRunning, false},
		{"the events are gone", nil, func(p *standing) { _ = os.Remove(p.vmm.path) }, phaseRunning, false},
		{"the VMM is paused after a pause of the send's own", []string{"booted", starting, pausing, "paused", failed}, func(p *standing) {
			p.vmm.set(func() { p.vmm.state = chapi.StatePaused })
		}, phaseRunning, false},
		{"the guest runs", []string{"booted", starting, failed}, nil, phaseFailed, false},
		{"the guest was resumed", []string{"booted", starting, pausing, "paused", failed, "resuming", "resumed"}, nil, phaseFailed, false},
	} {
		// recorded: the doubt comes once the record names the standstill.
		for _, recorded := range []bool{false, true} {
			if tt.recorded && !recorded {
				continue // sendOutcome thaws it: it never sent Complete
			}
			t.Run(fmt.Sprintf("%s, recorded %v", tt.name, recorded), func(t *testing.T) {
				p := newStanding(t, tt.events...)
				p.s.cancel()
				p.s.wg.Wait()
				if recorded {
					rec := p.rec()
					rec.Standstill = &vmstate.Standstill{Since: time.Now()}
					rec.Migration.Phase = phaseFailed
					if err := p.store.Save(rec); err != nil {
						t.Fatal(err)
					}
				}
				p.vmm.set(func() { p.vmm.diskAnswers = true }) // a pause would succeed
				if tt.change != nil {
					tt.change(p)
				}
				pauses, resumes, _ := p.vmm.calls()
				p.start()
				want, over := tt.phase, tt.phase == phaseFailed
				if recorded {
					want = phaseFailed
				}
				if want != phaseRunning {
					p.await(want, func(r *vmstate.Record) bool { return r.Migration.Phase == want && (!over || r.Standstill == nil) })
				}
				time.Sleep(300 * time.Millisecond)
				rec := p.rec()
				if got := rec.Migration.Phase; got != want {
					t.Errorf("the migration is %s, want %s", got, want)
				}
				if got := rec.Standstill != nil; got != (recorded && !over) {
					t.Errorf("the record names a standstill: %v", got)
				}
				if a, b, _ := p.vmm.calls(); a != pauses || b != resumes {
					t.Errorf("the VM was paused %d times and resumed %d times, want neither", a-pauses, b-resumes)
				}
			})
		}
	}
}

// TestTheDoubtIsReported: once the event monitor had its time to write, the
// migration says that nobody knows whether the guest runs.
func TestTheDoubtIsReported(t *testing.T) {
	p := newStanding(t, "booted", eventMigrationStarting, chapi.EventPausing)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(p.vmm.path, old, old); err != nil {
		t.Fatal(err)
	}
	rec := p.await("the message", func(r *vmstate.Record) bool { return r.Migration.Message == msgVcpusUnknown })
	if rec.Migration.Phase != phaseRunning {
		t.Fatalf("the migration is %s", rec.Migration.Phase)
	}
}

// TestACancelledSendsStandstill: a send that was cancelled as its pause
// failed is CANCELLED at once, and its guest taken out of its standstill all
// the same.
func TestACancelledSendsStandstill(t *testing.T) {
	p := newStanding(t, "booted", eventMigrationStarting, chapi.EventPausing) // its end is not written yet
	if _, err := p.s.CancelMigration(t.Context(), &machinev1alpha1.CancelMigrationRequest{Ref: p.ref, AttemptId: "attempt-1", TargetEndpoint: "ch-migrate://h:1/t"}); err != nil {
		t.Fatal(err)
	}
	p.vmm.set(func() { p.vmm.event(chapi.EventMigrationCancelled) })
	rec := p.await("CANCELLED", func(r *vmstate.Record) bool { return r.Migration.Phase == phaseCancelled })
	if rec.Standstill == nil || !strings.Contains(rec.Migration.Message, "stands still") {
		t.Fatalf("the record: %+v, %+v", rec.Migration, rec.Standstill)
	}
	p.notHandedOver(phCancelled)
	p.restart()
	p.notHandedOver(phCancelled)
	p.tried(2)
	p.vmm.set(func() { p.vmm.diskAnswers = true })
	p.await("the guest going on", ended(phaseCancelled))
}

// TestAPowerOffEndsAStandstill: the VM is shut down, and its VMM killed when
// its dead disks keep it from that. Nothing is tried any more after.
func TestAPowerOffEndsAStandstill(t *testing.T) {
	for _, tt := range []struct {
		name            string
		hangs, restart  bool
		wantKilled      bool
		killsFail       int
		wantPhase       string
		wantObserved    machinev1alpha1.MachineState
		wantMessagePart string
	}{
		{name: "the VMM shuts it down", wantPhase: phaseFailed, wantObserved: machinev1alpha1.MachineState_MACHINE_STATE_STOPPED, wantMessagePart: "the VM ended since"},
		{name: "the VMM hangs", hangs: true, wantKilled: true, wantPhase: phaseFailed, wantObserved: machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED},
		{name: "the VMM hangs, and its unit ends at the third kill", hangs: true, killsFail: 2, wantKilled: true, wantPhase: phaseFailed, wantObserved: machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED},
		{name: "the VMM hangs, and the runtime is restarted", hangs: true, restart: true, wantKilled: true, wantPhase: phaseFailed, wantObserved: machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newStanding(t)
			p.vmm.set(func() { p.vmm.hangs = tt.hangs })
			*p.units.fail = tt.killsFail
			p.await("the standstill", stands)
			if _, err := p.s.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: p.ref, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
				t.Fatal(err)
			}
			if tt.restart {
				p.restart()
			}
			rec := p.await(tt.wantPhase, ended(tt.wantPhase))
			if !strings.Contains(rec.Migration.Message, tt.wantMessagePart) {
				t.Errorf("message %q", rec.Migration.Message)
			}
			if m := p.s.observe(t.Context(), rec); m.GetState() != tt.wantObserved {
				t.Errorf("the machine is %v, want %v", m.GetState(), tt.wantObserved)
			}
			p.units.mu.Lock()
			killed := slices.Contains(p.units.killed, standingID)
			p.units.mu.Unlock()
			if killed != tt.wantKilled {
				t.Errorf("the VMM was killed: %v, want %v", killed, tt.wantKilled)
			}
			pauses, resumes, shutdowns := p.vmm.calls()
			time.Sleep(200 * time.Millisecond)
			if a, b, _ := p.vmm.calls(); a != pauses || b != resumes || resumes != 0 || shutdowns != 1+tt.killsFail {
				t.Errorf("pauses %d then %d, resumes %d, shutdowns %d", pauses, a, b, shutdowns)
			}
		})
	}
}

// order is what the VMM was asked, in order.
func (v *standingVMM) order() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strings.Join(v.calledInOrder, " ")
}

func (p *standing) power(power machinev1alpha1.Power) {
	p.t.Helper()
	if _, err := p.s.UpdatePower(context.Background(), &machinev1alpha1.UpdatePowerRequest{Ref: p.ref, Power: power}); err != nil {
		p.t.Error(err)
	}
}

// off waits until the machine is STOPPED.
func (p *standing) off() {
	p.t.Helper()
	p.await("the VM's end", func(r *vmstate.Record) bool {
		return r.Standstill == nil && p.s.observe(p.t.Context(), r).GetState() == machinev1alpha1.MachineState_MACHINE_STATE_STOPPED
	})
}

// TestAPoweredOffGuestShutsDownCleanly: disks that answer within the
// graceful timeout let the guest go on; it gets the power button and shuts
// down itself. One that ignores the button is stopped at the timeout, as ever.
func TestAPoweredOffGuestShutsDownCleanly(t *testing.T) {
	for _, tt := range []struct {
		name          string
		deaf, restart bool
		want          string
	}{
		{name: "it shuts down", want: "resume button"},
		{name: "it shuts down, after a restart", restart: true, want: "resume button"},
		{name: "it ignores the button", deaf: true, want: "resume button shutdown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newStanding(t)
			p.s.cfg.GracefulStopTimeout = 2 * time.Second
			p.vmm.set(func() { p.vmm.deaf = tt.deaf })
			p.await("the standstill", stands)
			p.power(machinev1alpha1.Power_POWER_OFF)
			p.tried(2) // the repair goes on
			if tt.restart {
				p.restart()
			}
			p.vmm.set(func() { p.vmm.diskAnswers = true })
			p.off()
			if got := p.vmm.order(); got != tt.want {
				t.Errorf("the VMM was asked %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNoResumeAfterTheHardStop: once the graceful timeout is over, a pause
// that succeeds, a POWER_ON and a restart in the middle of the stop do not
// let the guest run again.
func TestNoResumeAfterTheHardStop(t *testing.T) {
	t.Run("the pause succeeds as the timeout ends", func(t *testing.T) {
		p := newStanding(t)
		p.await("the standstill", stands)
		p.vmm.set(func() {
			p.vmm.diskAnswers = true
			p.vmm.onPaused = func() {
				p.power(machinev1alpha1.Power_POWER_OFF)
				time.Sleep(150 * time.Millisecond) // past the graceful timeout
			}
		})
		p.off()
		if got := p.vmm.order(); got != "shutdown" {
			t.Errorf("the VMM was asked %q, want only the shutdown", got)
		}
	})
	t.Run("a POWER_ON and a restart during the stop", func(t *testing.T) {
		p := newStanding(t)
		p.vmm.set(func() { p.vmm.hangs = true })
		*p.units.fail = 1000
		p.await("the standstill", stands)
		p.power(machinev1alpha1.Power_POWER_OFF)
		p.await("the hard stop", func(r *vmstate.Record) bool { return r.HardStop })
		if _, err := p.s.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: p.ref, Power: machinev1alpha1.Power_POWER_ON}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("POWER_ON during the hard stop: %v, want FAILED_PRECONDITION", err)
		}
		p.restart()
		p.vmm.set(func() { p.vmm.diskAnswers = true })
		time.Sleep(500 * time.Millisecond)
		p.units.mu.Lock()
		*p.units.fail = 0
		p.units.mu.Unlock()
		p.await("the VM's end", func(r *vmstate.Record) bool { return r.Standstill == nil })
		if got := p.vmm.order(); strings.Contains(got, "resume") {
			t.Errorf("the VMM was asked %q", got)
		}
	})
}

// TestAPowerOnTakesAPowerOffBack: within the graceful timeout; the guest goes
// on when its disks answer.
func TestAPowerOnTakesAPowerOffBack(t *testing.T) {
	p := newStanding(t)
	p.s.cfg.GracefulStopTimeout = 300 * time.Millisecond
	p.await("the standstill", stands)
	p.power(machinev1alpha1.Power_POWER_OFF)
	p.power(machinev1alpha1.Power_POWER_ON)
	time.Sleep(400 * time.Millisecond)
	p.vmm.set(func() { p.vmm.diskAnswers = true })
	p.await("the guest going on", ended(phaseFailed))
	if got := p.vmm.order(); got != "resume" {
		t.Errorf("the VMM was asked %q, want only the resume", got)
	}
}

// TestAPowerOffRacesTheResume lets the end of a graceful timeout, or a
// Delete, and the disks' answer come at once, in any order: the guest is
// never resumed after its hard stop, and the machine always ends off.
func TestAPowerOffRacesTheResume(t *testing.T) {
	ran := 0
	for i := range 60 {
		p := newStanding(t)
		p.s.cfg.GracefulStopTimeout = 20 * time.Millisecond
		p.vmm.set(func() { p.vmm.deaf = true })
		p.await("the standstill", stands)
		if i%4 == 3 {
			go p.vmm.set(func() { p.vmm.diskAnswers = true })
			time.Sleep(time.Duration(i) * time.Millisecond / 3)
			if _, err := p.s.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: p.ref}); err != nil {
				t.Fatal(err)
			}
			_, resumes, _ := p.vmm.calls()
			time.Sleep(100 * time.Millisecond)
			if _, after, _ := p.vmm.calls(); after != resumes {
				t.Fatalf("round %d: resumed after the Delete was answered", i)
			}
		} else {
			p.power(machinev1alpha1.Power_POWER_OFF)
			time.Sleep(time.Duration(i) * time.Millisecond / 2)
			p.vmm.set(func() { p.vmm.diskAnswers = true })
			p.off()
			switch got := p.vmm.order(); {
			case strings.HasPrefix(got, "resume"):
				ran++
			case strings.Contains(got, "resume"):
				t.Fatalf("round %d: the VMM was asked %q: resumed after the hard stop", i, got)
			}
		}
		p.s.cancel()
		p.s.wg.Wait()
	}
	t.Logf("the guest went on before its hard stop in %d of 45 rounds", ran)
}

// TestAPowerOffTheEventsDoNotExplain: a doubt keeps the VM from being paused
// or resumed, not from being powered off.
func TestAPowerOffTheEventsDoNotExplain(t *testing.T) {
	p := newStanding(t)
	p.await("the standstill", stands)
	_ = os.Remove(p.vmm.path)
	if _, err := p.s.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: p.ref, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	p.await("the end", ended(phaseFailed))
	if _, resumes, shutdowns := p.vmm.calls(); resumes != 0 || shutdowns != 1 {
		t.Errorf("%d resumes and %d shutdowns, want 0 and 1", resumes, shutdowns)
	}
}
