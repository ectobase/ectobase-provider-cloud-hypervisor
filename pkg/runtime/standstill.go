// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// A guest's standstill after a failed migration.
//
// cloud-hypervisor pauses a VM for the last part of a send: it stops the
// vCPUs, then waits up to 30 s per disk for the requests the disk has
// outstanding. When a disk does not answer in time (its storage is
// unreachable), the pause and with it the send fail, before anything of the
// last part was sent. But the VM's state stays Running while its vCPUs stay
// stopped, and only a Paused VM is resumed after a failed send
// (cloud-hypervisor 55, Vm::pause and Vmm::check_migration; main has the same
// as of December 2026). The guest stands still for good, vm.info calls it
// Running, and vm.resume is refused.
//
// The way out is a pause that succeeds: vm.pause again, which finds the vCPUs
// stopped, drains the same requests, and leaves the VM Paused; then
// vm.resume. It works once the storage answers, or refuses, the requests.
//
// What tells a standstill is the event monitor's file, which outlives this
// process: the send's pause began ("pausing") and never ended, and the send
// is over (vcpusAfterSend). The migration is FAILED (or CANCELLED) at once,
// for nothing was handed over nor will be, and the same write records the
// standstill (vmstate.Record.Standstill), before the first vm.pause: the
// machine is PAUSED while it stands. Meanwhile one background task
// (unstick/<id>) alone changes the VM's state: it pauses, resumes, and
// carries a POWER_OFF out: until its graceful timeout the guest may still go
// on, and then sees the power button and shuts down cleanly; after it comes
// the hard stop, and after that never a resume.

// vcpus is what the event monitor says of a VM's vCPUs after a send that
// handed nothing over.
type vcpus int

const (
	// vcpusUnknown: the events do not say, or contradict themselves. Nothing
	// is done to the VM, and its guest is not said to run.
	vcpusUnknown vcpus = iota
	// vcpusRun: the send's pause never began, or the VM was resumed.
	vcpusRun
	// vcpusStand: the send's pause failed and left them stopped, and so did
	// every vm.pause since.
	vcpusStand
	// vcpusPaused: a vm.pause after such a send succeeded; vm.resume is due.
	vcpusPaused
	// vcpusGone: the VM was shut down.
	vcpusGone
)

// vcpuEvents are the events that say what the vCPUs do.
var vcpuEvents = []string{
	chapi.EventPausing, chapi.EventPaused, chapi.EventResuming, chapi.EventResumed,
	"booting", "booted", "rebooting", "rebooted", "shutdown", "deleted",
}

// vcpusAfterSend reads from events what the vCPUs do after the send that
// started at events[from:], and, for a standstill, when the send's pause
// began, on the monitor's clock. The caller knows that no migration runs.
// started: a send is known to have started, so events without one are
// incomplete.
func vcpusAfterSend(events []chapi.Event, from int, started bool) (vcpus, chapi.Timestamp) {
	var none chapi.Timestamp
	if len(events) < from {
		// The file lost events it had when the send started.
		return vcpusUnknown, none
	}
	events = events[max(from, 0):]
	if chapi.LastOf(events, 0, eventMigrationStarting) == "" {
		// No send started; a guest that stopped otherwise is no standstill.
		if last := chapi.LastOf(events, 0, vcpuEvents...); started {
			return vcpusUnknown, none
		} else if last == "" || last == "booted" || last == "rebooted" || last == chapi.EventResumed {
			return vcpusRun, none
		}
		return vcpusUnknown, none
	}
	end := -1
	for i, e := range events {
		if e.Event == chapi.EventMigrationFailed || e.Event == chapi.EventMigrationCancelled {
			end = i
		}
	}
	if end < 0 {
		// The send is over and the monitor has not said so: not yet, or an
		// event is missing.
		return vcpusUnknown, none
	}
	since := none
	for _, e := range events[:end] {
		if e.Event == chapi.EventPausing {
			since = e.Timestamp
		}
	}
	before, after := chapi.LastOf(events[:end], 0, vcpuEvents...), chapi.LastOf(events, end, vcpuEvents...)
	switch after {
	case chapi.EventResumed, "booted", "rebooted":
		return vcpusRun, none
	case "shutdown", "deleted":
		return vcpusGone, since
	}
	switch {
	case after == "" && (before == "" || before == chapi.EventResumed):
		return vcpusRun, none
	case before == chapi.EventPausing && (after == "" || after == chapi.EventPausing):
		return vcpusStand, since
	case before == chapi.EventPausing && (after == chapi.EventPaused || after == chapi.EventResuming):
		return vcpusPaused, since
	}
	// Among them a send that failed after its pause succeeded: the VMM
	// resumes that guest itself.
	return vcpusUnknown, none
}

// vcpusOf is vcpusAfterSend of machine id's migration m now, with the
// wall-clock time of a standstill's start.
func (s *Server) vcpusOf(id string, m *vmstate.Migration, started bool) (vcpus, time.Time) {
	events, err := chapi.ReadEvents(filepath.Join(s.store.Dir(id), eventsFile))
	if err != nil {
		s.log.Warn("reading the event monitor", "id", id, "error", err)
		return vcpusUnknown, time.Time{}
	}
	v, at := vcpusAfterSend(events, m.EventsFrom, started)
	if v != vcpusStand {
		return v, time.Time{}
	}
	if _, err := s.uptime(id); err != nil {
		return vcpusUnknown, time.Time{}
	}
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	return v, s.clocks[id].Add(at.Since()).UTC().Round(time.Second)
}

// neverForwarded reports whether it is certain that machine id's last send
// cannot hand its guest over any more: its relay has ended, and left neither
// marker of Complete (it records complete-forwarded, durably, before it
// sends Complete on). Any doubt is a no.
func (s *Server) neverForwarded(ctx context.Context, id string) bool {
	// The relay's state first, then its markers (see sendOutcome).
	relay, err := s.cfg.Launcher.Status(ctx, launcher.RelayID(id))
	if err != nil || relay.State == launcher.Running {
		return false
	}
	for _, f := range []string{migration.ForwardedFile, migration.AckedFile} {
		if _, err := os.Stat(filepath.Join(s.store.Dir(id), f)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// standstillMessage is why a migration ended whose source's guest stands
// still.
func standstillMessage(since time.Time) string {
	return fmt.Sprintf("the guest's disks did not answer within the 30s cloud-hypervisor gives them when it pauses the guest for the switchover: "+
		"the send failed before anything was handed over, and the guest stands still since %s; the machine is PAUSED until its storage answers, or it is powered off", since.Format(time.RFC3339))
}

// msgVcpusUnknown is the message of a migration that ended without a
// handover and whose events do not say whether the guest runs.
const msgVcpusUnknown = "the send ended and nothing was handed over, but the VMM's event monitor does not say whether the guest runs; it is left as it is; resolve it with compute.ectobase.dev/recover"

// refuseStandstill refuses what a guest that stands still cannot take:
// FAILED_PRECONDITION, transient, like refuseWhileMigrating.
func refuseStandstill(rec *vmstate.Record, what string) error {
	if rec.Standstill == nil {
		return nil
	}
	return failedPrecondition("machine %s: %s waits: %s; retry", rec.Ref.ID, what, standstillMessage(rec.Standstill.Since))
}

var (
	// unstickBackoff is the wait after a vm.pause that failed; it doubles up
	// to unstickBackoffMax. The VMM answers no call during a vm.pause, so the
	// waits are also when a power off gets through.
	unstickBackoff, unstickBackoffMax = time.Second, 30 * time.Second
	// pauseTimeout bounds one vm.pause (30 s per disk). One it cuts off goes
	// on in the VMM, and the events tell how it ended.
	pauseTimeout = 2 * time.Minute
	// shutdownTimeout bounds the vm.shutdown of a guest that stands still. It
	// covers a vm.pause still running. With the storage dead the VMM never
	// answers: it waits for the requests before it closes the disks.
	shutdownTimeout = 45 * time.Second
)

// startUnstick starts the task that ends machine id's standstill, unless it
// runs.
func (s *Server) startUnstick(id string) {
	s.startBackground("unstick/"+id, func(ctx context.Context) { s.unstick(ctx, id) })
}

// unstick ends machine id's standstill: it tries until the guest goes on,
// without a limit, or until the machine is powered off or gone.
func (s *Server) unstick(ctx context.Context, id string) {
	backoff := unstickBackoff
	for {
		done := s.unstickOnce(ctx, id)
		if done || ctx.Err() != nil {
			return
		}
		// The end of a POWER_OFF's graceful timeout ends the wait, unless its
		// stop was just tried.
		tried := s.stopDue(id)
		for end := time.Now().Add(backoff); time.Now().Before(end) && (tried || !s.stopDue(id)); {
			select {
			case <-ctx.Done():
				return
			case <-time.After(min(500*time.Millisecond, time.Until(end))):
			}
		}
		backoff = min(2*backoff, unstickBackoffMax)
	}
}

// stopDue reports whether machine id's hard stop is due.
func (s *Server) stopDue(id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	return err == nil && hardStopDue(rec)
}

// hardStopDue: rec's standstill is being stopped hard, or the graceful
// timeout of its POWER_OFF is over.
func hardStopDue(rec *vmstate.Record) bool {
	return rec.Standstill != nil && rec.Standstill.Stopping || wantsOff(rec) && !time.Now().Before(rec.StopDeadline)
}

// beginHardStop records that machine id's hard stop begins, when it is due,
// and reports whether it may. Once recorded, a later POWER_ON or a restart
// does not take it back: the VMM may have the vm.shutdown already.
func (s *Server) beginHardStop(id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if err != nil || rec.Standstill == nil || !hardStopDue(rec) {
		return false
	}
	if rec.Standstill.Stopping {
		return true
	}
	rec.Standstill.Stopping = true
	if err := s.store.Save(rec); err != nil {
		s.log.Error("saving the stop of a machine", "id", id, "error", err)
		return false
	}
	return true
}

func wantsOff(rec *vmstate.Record) bool {
	spec, err := rec.MachineSpec()
	return err == nil && spec.GetPower() == machinev1alpha1.Power_POWER_OFF
}

// unstickOnce is one try. done: the standstill is over, or the machine is.
//
// It pauses the VM only while everything says that it stands still: the
// record, the relay and its markers (neverForwarded), the events, and the
// VMM's own Running. While the record says so nothing else boots or resumes
// the VM, so the guest cannot start to run between the look and the pause.
func (s *Server) unstickOnce(ctx context.Context, id string) (done bool) {
	unlock := s.lock(id)
	rec, err := s.store.Load(id)
	unlock()
	switch {
	case errors.Is(err, vmstate.ErrNoRecord):
		return true
	case err != nil:
		s.log.Warn("reading a machine that stands still", "id", id, "error", err)
		return false
	case rec.Standstill == nil || rec.Migration == nil:
		return true
	}
	unit, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return false
	}
	if unit.State != launcher.Running {
		return s.endStandstill(id)
	}
	v, _ := s.vcpusOf(id, rec.Migration, true)
	if v == vcpusRun {
		// Resumed before a restart, or past a timeout.
		return s.endStandstill(id)
	}
	due := hardStopDue(rec)
	if due && !s.beginHardStop(id) {
		return false // a POWER_ON came first
	}
	if due || v == vcpusGone {
		// Gone: a vm.shutdown began. That the VMM finished it is seen here too.
		return s.stopStanding(ctx, id) && s.endStandstill(id)
	}
	if unit.Frozen || !s.neverForwarded(ctx, id) {
		s.log.Error("a machine recorded as standing still may have been handed over: it is left as it is", "id", id)
		return false
	}
	c := s.client(id)
	info, err := c.Info(ctx)
	switch {
	case errors.Is(err, chapi.ErrNotCreated), err == nil && info.State == chapi.StateCreated:
		return s.endStandstill(id)
	case err != nil:
		return false
	case v == vcpusStand && info.State == chapi.StateRunning:
		pctx, cancel := context.WithTimeout(ctx, pauseTimeout)
		err := c.Pause(pctx)
		cancel()
		if err != nil {
			s.log.Info("the guest still stands still: its disks do not answer", "id", id, "error", err)
			return false
		}
	case v == vcpusPaused && info.State == chapi.StatePaused:
		// A vm.pause of ours, before a restart or past its timeout.
	default:
		s.log.Warn("a machine that stands still is left as it is: its events and its state do not match", "id", id, "state", info.State)
		return false
	}
	return s.resumeStanding(ctx, id)
}

// resumeStanding resumes machine id's guest, which a vm.pause of this task
// left Paused, and ends its standstill. It holds the machine's lock over
// both and reads the record under it: a guest whose hard stop is due is not
// resumed. One with a POWER_OFF whose graceful timeout runs is, and gets the
// power button at once (clearStandstill).
func (s *Server) resumeStanding(ctx context.Context, id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if err != nil || rec.Standstill == nil || hardStopDue(rec) || ctx.Err() != nil {
		return false // the next try sees why
	}
	if err := s.client(id).Resume(ctx); err != nil {
		s.log.Warn("resuming a guest that stood still", "id", id, "error", err)
		return false
	}
	s.log.Info("the guest goes on: its disks answered", "id", id, "stood_still_since", rec.Standstill.Since)
	return s.clearStandstill(rec, true)
}

// stopStanding stops machine id, whose guest stands still, hard:
// vm.shutdown, and where the VMM does not finish
// it, because the storage still answers nothing, the end of the VMM. It
// reports whether the VM is gone.
func (s *Server) stopStanding(ctx context.Context, id string) bool {
	c := s.client(id)
	gone := func() bool {
		info, err := s.client(id).Info(ctx)
		return errors.Is(err, chapi.ErrNotCreated) || err == nil && info.State == chapi.StateCreated
	}
	if gone() {
		return true
	}
	c.Timeout = shutdownTimeout
	err := c.Shutdown(ctx)
	if err == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	if gone() {
		return true
	}
	s.log.Warn("killing the VMM of a machine to be powered off: its guest stands still, and its disks do not answer", "id", id, "error", err)
	if err := s.cfg.Launcher.Kill(ctx, id); err != nil {
		s.log.Error("killing the VMM", "id", id, "error", err)
		return false
	}
	st, err := s.cfg.Launcher.Status(ctx, id)
	return err == nil && st.State != launcher.Running
}

// endStandstill ends machine id's standstill in its record: its guest runs,
// or its VM is gone. It reports whether that is saved.
func (s *Server) endStandstill(id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if errors.Is(err, vmstate.ErrNoRecord) {
		return true
	}
	if err != nil {
		return false
	}
	if rec.Standstill == nil || rec.Migration == nil {
		return true
	}
	v, _ := s.vcpusOf(id, rec.Migration, true)
	return s.clearStandstill(rec, v == vcpusRun)
}

// clearStandstill is endStandstill of rec, whose lock is held. runs: its
// guest runs again; a POWER_OFF then goes on as an ordinary one.
func (s *Server) clearStandstill(rec *vmstate.Record, runs bool) bool {
	id := rec.Ref.ID
	rec.Standstill = nil
	if runs {
		rec.Migration.Message += "; the guest runs again since " + time.Now().UTC().Format(time.RFC3339)
	} else {
		rec.Migration.Message += "; the VM ended since"
	}
	if err := s.store.Save(rec); err != nil {
		s.log.Error("saving the end of a standstill", "id", id, "error", err)
		return false
	}
	if deadline := rec.StopDeadline; runs && wantsOff(rec) {
		s.startBackground("stop/"+id, func(ctx context.Context) { s.powerOff(ctx, id, deadline) })
	}
	return true
}
