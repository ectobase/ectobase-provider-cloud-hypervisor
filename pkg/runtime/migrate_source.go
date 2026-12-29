// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// The migration phases, as the record keeps them.
var (
	phaseRunning   = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING.String()
	phaseSucceeded = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED.String()
	phaseFailed    = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED.String()
	phaseCancelled = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED.String()
)

// eventMigrationStarting is the event a send's worker emits as it starts.
const eventMigrationStarting = "migration-starting"

// msgCancelled is the message of a migration CancelMigration stopped.
const msgCancelled = "cancelled by CancelMigration"

// msgUnanswered is the message of a migration whose Complete was
// forwarded and never answered.
const msgUnanswered = "Complete was forwarded to the target and its answer never came back: " +
	"the target may hold the guest, paused; the source VMM is frozen; " +
	"resolve it: " + resolveForwarded

// resolveForwarded says how an operator resolves a migration whose Complete
// was forwarded (https://cloud-hypervisor.ectobase.dev/operate/stuck-migration/).
const resolveForwarded = "if the target has migration-receive-finished and its VMM still runs, roll it forward (ectobase-ch-machineruntime roll-forward); " +
	"otherwise (also when the target VMM died after the receive) kill the target VMM, then resolve it with compute.ectobase.dev/recover"

// recoversItself ends the message of a source that ended: its host asks core for the
// recovery, which needs no order then.
const recoversItself = "core recovers the VM from its volumes by itself"

// relayWait bounds the waits for a relay: that it takes its config, and its socket.
var relayWait = 10 * time.Second

// Migrate starts sending an ACTIVE machine to a target endpoint, as the
// attempt attempt_id: the machine's source relay, a unit of its own, takes
// the VMM's vm.send-migration stream on relay.sock, dials the target and
// carries the stream, recording the switchover (complete-forwarded,
// complete-acked). An attempt is bound to its machine and endpoint (another
// is CONFLICT) and has one outcome: a repeated Migrate of it returns its
// status, and one of an attempt CancelMigration cancelled is refused
// CANCELLED. The tombstone check and the relay's start happen under the
// machine's lock, which CancelMigration holds to write a tombstone, so the
// two serialize. While an attempt runs, a Migrate of another is CONFLICT.
func (s *Server) Migrate(ctx context.Context, req *machinev1alpha1.MigrateRequest) (*machinev1alpha1.MigrateResponse, error) {
	endpoint, attempt := req.GetTargetEndpoint(), req.GetAttemptId()
	if endpoint == "" {
		return nil, status.Error(codes.InvalidArgument, "Migrate needs a target endpoint")
	}
	if err := checkAttempt(attempt); err != nil {
		return nil, err
	}
	ref := req.GetRef()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.use(ref)
	if err != nil {
		return nil, err
	}
	if st, known, err := s.attemptStatus(rec, attempt, endpoint); known || err != nil {
		if err == nil && st.GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED {
			err = eristatus.Cancelled("attempt %s of machine %s was cancelled", attempt, ref.GetId())
		}
		if err != nil {
			return nil, err
		}
		return &machinev1alpha1.MigrateResponse{Migration: st}, nil
	}
	if rec.Mode != subject.Active {
		return nil, eristatus.ModeConflict("machine %s is not active and cannot be migrated", ref.GetId())
	}
	spec, err := rec.MachineSpec()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	if err := s.refuseLive(spec); err != nil {
		return nil, err
	}
	if m := rec.Migration; m != nil && m.Phase == phaseRunning {
		return nil, eristatus.Conflict("machine %s is already migrating (attempt %s)", ref.GetId(), m.AttemptID)
	}
	if s.migrateHook != nil {
		s.migrateHook()
	}
	if _, _, err := migration.ParseEndpoint(endpoint); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	id := rec.Ref.ID
	if err := s.checkRunning(ctx, rec); err != nil {
		return nil, err
	}
	if err := s.checkVMMVersion(ctx, id); err != nil {
		return nil, err
	}
	if err := fits(rec, endpoint); err != nil {
		return nil, err
	}
	conf, _, err := s.cfg.Migration.Files.Load()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	// No migration runs: a leftover relay unit and the files of an earlier
	// (ended) migration go.
	if err := s.cfg.Launcher.Kill(ctx, launcher.RelayID(id)); err != nil {
		return nil, unavailable("%v", err)
	}
	dir := s.store.Dir(id)
	if err := removeFiles(dir, migration.ForwardedFile, migration.AckedFile, migration.DeliveredFile, migration.StatusFile, relaySocket); err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}
	events, err := chapi.ReadEvents(filepath.Join(dir, eventsFile))
	if err != nil {
		return nil, unavailable("%v", err)
	}
	if err := s.claimAttempt(attempt, id); err != nil {
		return nil, err
	}
	archive(rec)
	rec.Migration = &vmstate.Migration{AttemptID: attempt, Phase: phaseRunning, TargetEndpoint: endpoint, EventsFrom: len(events)}
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", id, err)
	}
	cfg := migration.RelayConfig{
		Role: migration.RoleSource, TLS: conf,
		MachineID: rec.Ref.MachineID, Epoch: rec.Ref.Epoch, Socket: relaySocket, Endpoint: endpoint, Attempt: attempt,
		VMM:           new(s.cfg.Launcher.Ref(id)),
		AcceptTimeout: migration.DefaultAcceptTimeout, Test: s.relayTest,
	}
	if err := s.startRelay(ctx, id, cfg); err != nil {
		// Nothing was sent: the guest runs on.
		rec.Migration.Phase, rec.Migration.Message = phaseFailed, fmt.Sprintf("starting the relay: %v", err)
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", id, err)
		}
		return &machinev1alpha1.MigrateResponse{Migration: migrationStatus(rec.Migration)}, nil
	}
	s.goBackground("send/"+id, func(ctx context.Context) { s.send(ctx, id) })
	return &machinev1alpha1.MigrateResponse{Migration: migrationStatus(rec.Migration)}, nil
}

// fits checks that the host behind endpoint gives rec's guest what it was started with, and that
// the relays understand each other. Core compares the hosts' groups, which is not enough. This host
// may have got another group since the VM started, by an update of the daemon or of KVM's settings,
// but the guest relies on what it found then. A host that was restarted keeps its old label until its
// daemon has answered. And a target that was prepared before an update of its daemon has a relay
// from before it, which only the endpoint tells. As for a guest that does not run (checkRunning), the
// answer is UNSUPPORTED, before anything is started or sent.
func fits(rec *vmstate.Record, endpoint string) error {
	guest, relay := migration.EndpointOffers(endpoint)
	switch {
	case relay != migration.ProtocolVersion:
		return eristatus.Unsupported("machine %s: the target was prepared with a relay of protocol %q, and this host's is of %q", rec.Ref.ID, relay, migration.ProtocolVersion)
	case rec.Guest == "":
		return eristatus.Unsupported("machine %s was started on a host without a migration group, so nobody knows what its guest relies on; it can move offline only", rec.Ref.ID)
	case rec.Guest != guest:
		return eristatus.Unsupported("machine %s was started with another CPU, KVM or Cloud Hypervisor (%s) than the target has (%q), and its guest relies on that; it can move offline only", rec.Ref.ID, rec.Guest, guest)
	}
	return nil
}

// checkRunning checks that rec's guest runs, for Migrate. A machine that
// is powered off, or whose VMM ended, moves offline only: UNSUPPORTED,
// which core's computelet takes as this attempt's definitive answer and
// reports Failed (computelet.Classify). A plain FAILED_PRECONDITION, or
// UNAVAILABLE, it would retry as transient: those are for a machine still
// being created, a paused guest (a failed send resumes it), a device whose
// hot-unplug is pending, and a VMM or manager that does not answer.
func (s *Server) checkRunning(ctx context.Context, rec *vmstate.Record) error {
	id := rec.Ref.ID
	if !rec.Created {
		return failedPrecondition("machine %s is still being created", id)
	}
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return unavailable("%v", err)
	}
	if st.State != launcher.Running {
		return eristatus.Unsupported("machine %s is not running: its VMM ended (%s); it can move offline only", id, exitString(st))
	}
	if err := refuseStandstill(rec, "a migration"); err != nil {
		return err
	}
	info, err := s.client(id).Info(ctx)
	switch {
	case errors.Is(err, chapi.ErrNotCreated):
		return eristatus.Unsupported("machine %s is not running: its VMM has no VM; it can move offline only", id)
	case err != nil:
		return unavailable("machine %s: %v", id, err)
	case info.State == chapi.StateCreated, info.State == chapi.StateShutdown:
		return eristatus.Unsupported("machine %s is not running: it is powered off; it can move offline only", id)
	case info.State != chapi.StateRunning:
		return failedPrecondition("machine %s is %s, not running", id, info.State)
	}
	// The devices are fixed while the migration runs (refuseWhileMigrating):
	// a hot-unplug that the guest may still complete would remove a device
	// during the send.
	for _, d := range rec.Detaching {
		if info.Has(d) {
			return failedPrecondition("machine %s: device %s is being hot-unplugged and the guest has not ejected it yet; migrate it once the detach is done", id, d)
		}
	}
	return nil
}

// refuseWhileMigrating refuses what would change rec's devices while its
// live migration runs, from Migrate until the attempt's outcome is
// recorded: the migration carries the device set it started with. It is
// FAILED_PRECONDITION, transient: the call is repeated once the migration
// ended.
func refuseWhileMigrating(rec *vmstate.Record, what string) error {
	if m := rec.Migration; m != nil && m.Phase == phaseRunning {
		return failedPrecondition("machine %s is migrating (attempt %s): %s waits until the migration ended; retry", rec.Ref.ID, m.AttemptID, what)
	}
	return refuseStandstill(rec, what)
}

// removeFiles removes names from dir, durably.
func removeFiles(dir string, names ...string) error {
	for _, n := range names {
		if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return syncDir(dir)
}

// syncDir fsyncs the directory dir.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// startRelay writes machine id's relay config and starts its relay unit,
// replacing a leftover one, and waits until the relay has taken the config: the host's key
// is in it, so none stays behind, whatever becomes of the migration (see dropRelayConfig for
// a daemon that dies in here).
func (s *Server) startRelay(ctx context.Context, id string, cfg migration.RelayConfig) error {
	dir, rid := s.store.Dir(id), launcher.RelayID(id)
	spec := launcher.Spec{Argv: append(append([]string(nil), s.cfg.Migration.Relay...), migration.RelayConfigFile), Dir: dir,
		// Its death, while it holds a source VMM, is not to come from the OOM
		// killer. A user manager cannot lower it, and leaves it.
		OOMScoreAdjust: -1000, Stamp: s.cfg.StateDir, Sandbox: s.relaySandbox()}
	start := func() error {
		if err := migration.WriteRelayConfig(dir, cfg); err != nil {
			return err
		}
		return s.cfg.Launcher.Start(ctx, rid, spec)
	}
	err := start()
	if errors.Is(err, launcher.ErrExists) {
		if err = s.replaceable(ctx, rid); err == nil {
			err = s.cfg.Launcher.Kill(ctx, rid)
		}
		if err == nil {
			err = start()
		}
	}
	started := err == nil
	if started {
		// Not the caller's to cut short: it takes as long as the relay to start.
		err = s.waitUnit(context.WithoutCancel(ctx), rid, "does not take its configuration", func() bool {
			_, err := os.Stat(filepath.Join(dir, migration.RelayConfigFile))
			return errors.Is(err, os.ErrNotExist)
		})
	}
	if err != nil {
		dropped, derr := migration.DropRelayConfig(dir)
		if derr != nil {
			return errors.Join(err, derr)
		}
		if started && !dropped {
			return nil // it took it just now
		}
	}
	return err
}

// dropRelayConfig removes a relay config of machine id that its relay will not take, as the
// daemon or the host died before the relay ran. One that runs takes it itself.
func (s *Server) dropRelayConfig(ctx context.Context, id string) error {
	switch st, err := s.cfg.Launcher.Status(ctx, launcher.RelayID(id)); {
	case err != nil:
		return err
	case st.State == launcher.Running:
		return nil
	}
	_, err := migration.DropRelayConfig(s.store.Dir(id))
	return err
}

// waitSocket waits up to relayWait for the socket path, while unit runs.
func (s *Server) waitSocket(ctx context.Context, unit, path string) error {
	return s.waitUnit(ctx, unit, "does not listen on "+filepath.Base(path), func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

// waitUnit waits up to relayWait until done, while unit runs. missing is what the unit does
// not do if it takes longer.
func (s *Server) waitUnit(ctx context.Context, unit, missing string, done func() bool) error {
	deadline := time.Now().Add(relayWait)
	for {
		if done() {
			return nil
		}
		if st, err := s.cfg.Launcher.Status(ctx, unit); err == nil && st.State != launcher.Running {
			return fmt.Errorf("%s ended (%s)", unit, exitString(st))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s %s", unit, missing)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// send has machine id's VMM send to its relay, then watches the outcome.
func (s *Server) send(ctx context.Context, id string) {
	sock := filepath.Join(s.store.Dir(id), relaySocket)
	if err := s.waitSocket(ctx, launcher.RelayID(id), sock); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("the source relay", "id", id, "error", err)
		}
		// The watch decides: the relay ended, or will, without Complete.
		s.watchSend(ctx, id)
		return
	}
	c := s.client(id)
	if s.cancelRequested(id) {
		// The VMM was never asked: the relay, which dials the target only
		// once the VMM connected, holds no stream.
		s.killRelay(ctx, id)
	} else if err := c.SendMigration(ctx, chapi.SendMigrationData{DestinationURL: "unix:" + relaySocket}); err != nil {
		var e *chapi.APIError
		if errors.As(err, &e) {
			// The VMM refused: it never connects to the relay.
			s.log.Info("send-migration refused", "id", id, "error", err)
			s.killRelay(ctx, id)
		} else {
			// The VMM may have started the send before the call failed.
			s.log.Warn("send-migration", "id", id, "error", err)
		}
	} else if s.cancelRequested(id) {
		// CancelMigration may have come before the VMM migrated.
		_ = c.CancelMigration(ctx)
	}
	s.watchSend(ctx, id)
}

// killRelay kills machine id's relay unit; only ever before its VMM
// connected.
func (s *Server) killRelay(ctx context.Context, id string) {
	if err := s.cfg.Launcher.Kill(ctx, launcher.RelayID(id)); err != nil {
		s.log.Warn("killing the relay", "id", id, "error", err)
	}
}

// cancelRequested reports whether CancelMigration asked to stop machine
// id's migration.
func (s *Server) cancelRequested(id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	return err == nil && rec.Migration != nil && rec.Migration.CancelRequested
}

// watchSend records the outcome of machine id's running migration, as
// sendOutcome reads it. It stops when the migration ended or the machine
// is gone; a record it cannot read or save is tried again.
func (s *Server) watchSend(ctx context.Context, id string) {
	for {
		unlock := s.lock(id)
		rec, err := s.store.Load(id)
		unlock()
		switch {
		case errors.Is(err, vmstate.ErrNoRecord):
			return
		case err != nil:
			s.log.Warn("reading a migrating machine", "id", id, "error", err)
		case rec.Migration == nil || rec.Migration.Phase != phaseRunning:
			return
		default:
			if s.applySend(id, s.sendOutcome(ctx, id, rec.Migration)) {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// outcome is a source's decision: phase "" while it runs (with message
// shown meanwhile, if any). cancellable: the guest runs on at the
// source untouched, so a requested cancel makes it CANCELLED. standsSince, when
// set: since when the failed send left the guest standing still.
type outcome struct {
	phase, message string
	cancellable    bool
	standsSince    time.Time
}

// final is the phase to record, given whether a cancel was requested.
func (o outcome) final(cancelRequested bool) string {
	if o.cancellable && cancelRequested && o.phase == phaseFailed {
		return phaseCancelled
	}
	return o.phase
}

// sendOutcome is the outcome of machine id's running migration m, from
// positive evidence only; the VMM's exit is never evidence:
//   - SUCCEEDED on complete-acked (the relay read the target's OK to
//     Complete) or on the VMM's migration-finished.
//   - While complete-forwarded stands without complete-acked, the target
//     may run the guest: it stays RUNNING, and once the relay has given
//     up (stranded, gone, or no answer within unansweredAfter), with the
//     operator's message. The source VMM is kept frozen meanwhile (the
//     relay froze it before it forwarded Complete); one found thawed is
//     frozen again, and the message says whether its guest resumed.
//   - FAILED (or CANCELLED) only once Complete can no longer reach the
//     target: the relay unit has ended without complete-forwarded. A VMM
//     the relay froze and left is thawed (it never sent Complete). Then a
//     VMM that is gone failed it; a running one is asked whether it still
//     migrates. FAILED says that nothing was handed over nor will be, not
//     that the guest runs: where the VMM's events show that the send left
//     the vCPUs stopped, the machine is PAUSED until standstill.go got them
//     running. A VM the VMM is still to resume, or whose events do not say
//     what its vCPUs do, stays RUNNING, and nothing is done to it. One that
//     is Created or gone after the send started is FAILED only if the events
//     show it shut down after the send had failed: otherwise it may have been
//     handed over; before the send started, it is.
//
// A frozen VMM keeps a complete-acked migration's OK only if
// complete-delivered stands; then it is thawed, to finish.
func (s *Server) sendOutcome(ctx context.Context, id string, m *vmstate.Migration) outcome {
	dir := s.store.Dir(id)
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	events, err := chapi.ReadEvents(filepath.Join(dir, eventsFile))
	if err != nil {
		s.log.Warn("reading the event monitor", "id", id, "error", err)
	}
	since := func(names ...string) string { return chapi.LastOf(events, m.EventsFrom, names...) }
	// The relay's state first, then its markers: a relay that ended has
	// written all of them.
	relay, err := s.cfg.Launcher.Status(ctx, launcher.RelayID(id))
	if err != nil {
		return outcome{}
	}
	unit, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return outcome{}
	}
	if has(migration.AckedFile) || since(chapi.EventMigrationFinished) != "" {
		if unit.Frozen && has(migration.DeliveredFile) {
			// The relay died between the OK and the thaw.
			s.thaw(ctx, id)
		}
		return outcome{phase: phaseSucceeded}
	}
	st, stErr := migration.ReadStatus(dir)
	if has(migration.ForwardedFile) {
		return s.unanswered(ctx, id, dir, relay, unit, stErr == nil && st.Stranded, since("paused", "resumed"))
	}
	if relay.State == launcher.Running {
		return outcome{}
	}
	if unit.Frozen {
		// The relay froze the VMM and died before it recorded Complete:
		// Complete never left.
		s.thaw(ctx, id)
	}
	why := "the send never started"
	if stErr == nil && st.Message != "" {
		why = st.Message
	}
	if unit.State != launcher.Running {
		return outcome{phase: phaseFailed, message: fmt.Sprintf("the VMM exited during the migration (%s); Complete never reached the target", exitString(unit))}
	}
	// Ask the VMM whether it still migrates. A cancel is harmless here:
	// the relay is gone, so no Complete can reach the target.
	c := s.client(id)
	err = c.CancelMigration(ctx)
	if e := (*chapi.APIError)(nil); !errors.As(err, &e) || e.Status != http.StatusConflict {
		return outcome{} // still migrating (or no answer)
	}
	started := since(eventMigrationStarting) != ""
	info, err := c.Info(ctx)
	// The events after the state: what they say of the vCPUs is no older.
	runs, stands := s.vcpusOf(id, m, started)
	switch {
	case (errors.Is(err, chapi.ErrNotCreated) || err == nil && info.State == chapi.StateCreated) && runs == vcpusGone:
		return outcome{phase: phaseFailed, message: why + "; the VM was shut down after the send had failed", cancellable: true}
	case (errors.Is(err, chapi.ErrNotCreated) || err == nil && info.State == chapi.StateCreated) && !started:
		// The guest powered off before the send: nothing was sent.
		return outcome{phase: phaseFailed, message: "the VM is not running: the send never started"}
	case errors.Is(err, chapi.ErrNotCreated):
		return outcome{message: "the VMM has no VM though Complete never reached the target; " + recoversItself}
	case err != nil:
		return outcome{}
	case info.State == chapi.StateRunning && runs == vcpusRun:
		return outcome{phase: phaseFailed, message: why, cancellable: true}
	case info.State == chapi.StateRunning && runs == vcpusStand:
		if !s.neverForwarded(ctx, id) {
			return outcome{}
		}
		return outcome{phase: phaseFailed, message: standstillMessage(stands), cancellable: true, standsSince: stands}
	case info.State == chapi.StateRunning:
		if fi, err := os.Stat(filepath.Join(dir, eventsFile)); err == nil && time.Since(fi.ModTime()) < eventsSettle {
			return outcome{} // the monitor writes a moment late
		}
		return outcome{message: msgVcpusUnknown}
	case info.State == chapi.StateCreated:
		return outcome{message: "the VM is Created though Complete never reached the target; " + recoversItself}
	}
	// Paused: the VMM resumes the guest after a failed send.
	return outcome{}
}

// eventsSettle is how long after its last event a VMM's event monitor may
// still be about to write.
const eventsSettle = 5 * time.Second

// unansweredAfter is how long a forwarded Complete may wait for its answer
// before the operator is told.
var unansweredAfter = time.Minute

// unanswered is the outcome of a migration whose Complete was forwarded
// and not acknowledged: RUNNING, its source VMM kept frozen. lastRun is
// the source's last paused or resumed event since the send.
func (s *Server) unanswered(ctx context.Context, id, dir string, relay, unit launcher.Status, stranded bool, lastRun string) outcome {
	resumed := false
	if unit.State == launcher.Running && !unit.Frozen {
		// The relay froze it before it forwarded Complete: something
		// thawed it. Freeze it again.
		resumed = lastRun == "resumed"
		if err := s.cfg.Launcher.Freeze(ctx, id); err != nil {
			s.log.Error("freezing the source VMM of an unanswered Complete", "id", id, "error", err)
		}
	}
	if relay.State == launcher.Running && !stranded {
		fi, err := os.Stat(filepath.Join(dir, migration.ForwardedFile))
		if err != nil || time.Since(fi.ModTime()) < unansweredAfter {
			return outcome{} // the answer is on its way
		}
	}
	switch {
	case resumed:
		return outcome{message: "Complete was forwarded to the target and its answer never came back, and the source resumed the guest: " +
			"both hosts may have run it; the source VMM is frozen now; resolve it with compute.ectobase.dev/recover"}
	case unit.State != launcher.Running:
		return outcome{message: "Complete was forwarded to the target and its answer never came back; the source VMM is gone (" +
			exitString(unit) + "): " + recoversItself + ", unless it is rolled forward before (ectobase-ch-machineruntime roll-forward), " +
			"which needs a target that has migration-receive-finished and whose VMM still runs"}
	}
	return outcome{message: msgUnanswered}
}

// thaw thaws machine id's VMM, logging a failure (the next look retries).
func (s *Server) thaw(ctx context.Context, id string) {
	if err := s.cfg.Launcher.Thaw(ctx, id); err != nil {
		s.log.Warn("thawing the VMM", "id", id, "error", err)
	}
}

// exitString says how a unit ended.
func exitString(st launcher.Status) string {
	switch {
	case st.State == launcher.Unknown:
		return "its unit is gone"
	case st.Signal != 0:
		return fmt.Sprintf("killed by signal %d", st.Signal)
	default:
		return fmt.Sprintf("exit status %d", st.ExitCode)
	}
}

// applySend records o for machine id's running migration: a terminal
// phase, or a new message while it runs. It reports whether the
// migration ended; false also when the record could not be saved.
func (s *Server) applySend(id string, o outcome) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if errors.Is(err, vmstate.ErrNoRecord) {
		return true
	}
	if err != nil {
		return false
	}
	m := rec.Migration
	if m == nil || m.Phase != phaseRunning {
		return true
	}
	if o.phase == "" {
		if o.message != "" && o.message != m.Message {
			m.Message = o.message
			if err := s.store.Save(rec); err != nil {
				s.log.Error("saving a migration's message", "id", id, "error", err)
			}
			s.log.Error("a migration needs the operator", "id", id, "message", o.message)
		}
		return false
	}
	// CancelRequested is read here, under the lock: a cancel that came
	// since the outcome was read counts.
	m.Phase, m.Message = o.final(m.CancelRequested), o.message
	if m.Phase == phaseCancelled {
		m.Message = msgCancelled
	}
	if !o.standsSince.IsZero() {
		// In one write with the phase: from here on the machine is PAUSED, and
		// its task alone acts on the VM, also on a POWER_OFF in progress.
		rec.Standstill = &vmstate.Standstill{Since: o.standsSince}
		if m.Phase == phaseCancelled {
			m.Message += "; " + o.message
		}
	}
	if err := s.store.Save(rec); err != nil {
		s.log.Error("saving a migration's outcome", "id", id, "error", err)
		return false
	}
	if m.Phase == phaseSucceeded {
		s.mu.Lock()
		s.endConsole(id, migratedAway(id))
		s.mu.Unlock()
	}
	if rec.Standstill != nil {
		s.log.Error("a failed send left a guest standing still", "id", id, "message", m.Message)
		s.stopBackground("stop/" + id)
		s.startUnstick(id)
	}
	return true
}

// CancelMigration cancels the migration attempt attempt_id, and returns its
// established outcome. An attempt the machine has no record of gets a
// tombstone, saved (fsynced) before the answer: a later Migrate of it is
// refused. A running one is asked to stop, at every call (best effort: past
// the switchover it completes), and reads CANCEL_REQUESTED until it ended;
// the relay is never cut: the VMM decides, and the outcome is read from it.
// An ended one keeps its outcome. Tombstones go only with the record, at
// DeleteMachine.
func (s *Server) CancelMigration(ctx context.Context, req *machinev1alpha1.CancelMigrationRequest) (*machinev1alpha1.CancelMigrationResponse, error) {
	endpoint, attempt := req.GetTargetEndpoint(), req.GetAttemptId()
	if err := checkAttempt(attempt); err != nil {
		return nil, err
	}
	if endpoint == "" {
		return nil, status.Error(codes.InvalidArgument, "CancelMigration needs the attempt's target endpoint")
	}
	ref := req.GetRef()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.use(ref)
	if err != nil {
		return nil, err
	}
	st, known, err := s.attemptStatus(rec, attempt, endpoint)
	if err != nil {
		return nil, err
	}
	if !known {
		if err := s.claimAttempt(attempt, rec.Ref.ID); err != nil {
			return nil, err
		}
		if rec.Attempts == nil {
			rec.Attempts = map[string]*vmstate.Attempt{}
		}
		rec.Attempts[attempt] = &vmstate.Attempt{Phase: phaseCancelled, TargetEndpoint: endpoint, Message: msgTombstone}
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving the tombstone of attempt %s of machine %s: %v", attempt, rec.Ref.ID, err)
		}
		return &machinev1alpha1.CancelMigrationResponse{Migration: attemptStatus(attempt, rec.Attempts[attempt])}, nil
	}
	m := rec.Migration
	if m == nil || m.AttemptID != attempt || m.Phase != phaseRunning {
		return &machinev1alpha1.CancelMigrationResponse{Migration: st}, nil
	}
	if !m.CancelRequested {
		m.CancelRequested = true
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	// A frozen VMM (past Complete) answers nothing, and could not cancel.
	if st, err := s.cfg.Launcher.Status(ctx, rec.Ref.ID); err == nil && st.Frozen {
		return &machinev1alpha1.CancelMigrationResponse{Migration: migrationStatus(m)}, nil
	}
	if err := s.client(rec.Ref.ID).CancelMigration(ctx); err != nil {
		s.log.Info("cancel-migration", "id", rec.Ref.ID, "error", err)
	}
	return &machinev1alpha1.CancelMigrationResponse{Migration: migrationStatus(m)}, nil
}

// msgTombstone is the message of an attempt CancelMigration cancelled
// before it started.
const msgTombstone = "cancelled by CancelMigration before it started"

// checkAttempt checks a migration attempt id: 1 to 64 letters, digits and
// dashes.
func checkAttempt(id string) error {
	if id == "" || len(id) > 64 || strings.Trim(id, "-0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return status.Errorf(codes.InvalidArgument, "attempt_id %q must be 1 to 64 letters, digits and dashes", id)
	}
	return nil
}

// attemptStatus is the status of rec's attempt, if rec knows it (known),
// checking that it is bound to rec and endpoint: an attempt of another
// machine, or to another endpoint, is CONFLICT. The caller holds rec's
// lock.
func (s *Server) attemptStatus(rec *vmstate.Record, attempt, endpoint string) (st *machinev1alpha1.MigrationStatus, known bool, err error) {
	if owner := s.attemptOwner(attempt); owner != "" && owner != rec.Ref.ID {
		return nil, false, eristatus.Conflict("attempt %s is of another machine", attempt)
	}
	switch {
	case rec.Migration != nil && rec.Migration.AttemptID == attempt:
		st = migrationStatus(rec.Migration)
	case rec.Attempts[attempt] != nil:
		st = attemptStatus(attempt, rec.Attempts[attempt])
	default:
		return nil, false, nil
	}
	if st.GetTargetEndpoint() != endpoint {
		return nil, true, eristatus.Conflict("attempt %s migrates machine %s to another endpoint", attempt, rec.Ref.ID)
	}
	return st, true, nil
}

// archive moves rec's latest attempt, which has ended, to its attempts, so
// that a new one can start: its outcome stays the attempt's.
func archive(rec *vmstate.Record) {
	m := rec.Migration
	if m == nil || m.AttemptID == "" {
		return
	}
	if rec.Attempts == nil {
		rec.Attempts = map[string]*vmstate.Attempt{}
	}
	rec.Attempts[m.AttemptID] = &vmstate.Attempt{Phase: m.Phase, TargetEndpoint: m.TargetEndpoint, Message: m.Message}
}

// attemptStatus is an attempt other than the latest as the wire's. A
// SUCCEEDED one handed the machine over.
func attemptStatus(id string, a *vmstate.Attempt) *machinev1alpha1.MigrationStatus {
	return &machinev1alpha1.MigrationStatus{
		Phase:           machinev1alpha1.MigrationPhase(machinev1alpha1.MigrationPhase_value[a.Phase]),
		TargetEndpoint:  a.TargetEndpoint,
		Message:         a.Message,
		AttemptId:       id,
		TransferStarted: a.Phase == phaseSucceeded,
	}
}

// claimAttempt binds attempt to machine id in the server's index of
// attempts, which adopt builds from the records: an attempt bound to
// another machine is CONFLICT.
func (s *Server) claimAttempt(attempt, id string) error {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if owner, ok := s.attempts[attempt]; ok && owner != id {
		return eristatus.Conflict("attempt %s is of another machine", attempt)
	}
	s.attempts[attempt] = id
	return nil
}

// attemptOwner is the machine attempt is bound to, "" if none.
func (s *Server) attemptOwner(attempt string) string {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	return s.attempts[attempt]
}

// indexAttempts binds the attempts of rec in the server's index, as adopt
// loads it.
func (s *Server) indexAttempts(rec *vmstate.Record) {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if m := rec.Migration; m != nil && m.AttemptID != "" {
		s.attempts[m.AttemptID] = rec.Ref.ID
	}
	for attempt := range rec.Attempts {
		s.attempts[attempt] = rec.Ref.ID
	}
}

// forgetAttempts unbinds the attempts of machine id, which DeleteMachine
// retires.
func (s *Server) forgetAttempts(id string) {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	for attempt, owner := range s.attempts {
		if owner == id {
			delete(s.attempts, attempt)
		}
	}
}
