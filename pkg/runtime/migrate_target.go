// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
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
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/tapdev"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// pollInterval is how often the watchers read the event monitor.
const pollInterval = 200 * time.Millisecond

// PinnedVMM is the cloud-hypervisor version (its --version line) live
// migration is implemented and tested for: the relays' paused receive
// speaks its migration protocol (pkg/migration). A host whose VMM is any
// other version keeps offline migration only: it advertises live
// migration "false", and PrepareMigration and Migrate are UNSUPPORTED.
const PinnedVMM = "cloud-hypervisor v55.0.0"

// refuseLive checks that this host and the machine can live-migrate.
func (s *Server) refuseLive(spec *machinev1alpha1.MachineSpec) error {
	if s.cfg.Migration == nil {
		return eristatus.Unsupported("live migration is disabled on this host")
	}
	if s.vmmVersion != PinnedVMM {
		return eristatus.Unsupported("live migration is unavailable on this host: it runs %q, and the paused receive is implemented for %q only", s.vmmVersion, PinnedVMM)
	}
	if s.group == "" {
		return eristatus.Unsupported("live migration is unavailable on this host: it has no migration group (%s)", s.noGroup)
	}
	if why := s.freezerProblem(); why != "" {
		return eristatus.Unsupported("live migration is unavailable on this host: the cgroup freezer does not work (%s)", why)
	}
	if why := liveRefusal(spec); why != "" {
		return eristatus.Unsupported("%s", why)
	}
	return nil
}

// checkVMMVersion refuses live migration with machine id's VMM unless it
// is the pinned version (a VMM started by an earlier binary may run on).
func (s *Server) checkVMMVersion(ctx context.Context, id string) error {
	ping, err := s.client(id).Ping(ctx)
	if err != nil {
		return unavailable("machine %s: %v", id, err)
	}
	if got := "cloud-hypervisor v" + ping.Version; got != PinnedVMM {
		return eristatus.Unsupported("machine %s's VMM is %q; live migration needs %q", id, got, PinnedVMM)
	}
	return nil
}

// route is where the router hands rec's token: its target relay.
func (s *Server) route(rec *vmstate.Record) migration.Route {
	return migration.Route{
		Handoff:   filepath.Join(s.store.Dir(rec.Ref.ID), migration.HandoffSocket),
		Expires:   rec.Receive.Expires,
		MachineID: rec.Ref.MachineID,
		Epoch:     rec.Ref.Epoch,
	}
}

// claimed reports whether rec's token was claimed: recorded in the
// record, or by the target relay. A claim the relay recorded is copied
// into the record (the caller holds rec's lock and saves it).
func (s *Server) claimed(rec *vmstate.Record) bool {
	if rec.Receive.Claimed {
		return true
	}
	if _, err := os.Stat(filepath.Join(s.store.Dir(rec.Ref.ID), migration.ClaimedFile)); err == nil {
		rec.Receive.Claimed = true
	}
	return rec.Receive.Claimed
}

// receivedPaused reports whether rec's VMM holds its received guest: the
// record says so, the target relay recorded it before the source heard
// of it, or the VMM's event monitor shows the receive finished (which,
// under the relay's paused completion, never means running). What it
// learns is copied into the record (State ReceivedPaused; the caller
// holds rec's lock and saves it).
func (s *Server) receivedPaused(rec *vmstate.Record) bool {
	r := rec.Receive
	if r.State != "" {
		return true
	}
	dir := s.store.Dir(rec.Ref.ID)
	if _, ok, err := migration.ReadReceivedPaused(dir); err == nil && ok {
		r.State = vmstate.ReceivedPaused
		return true
	}
	if r.Outcome == chapi.EventMigrationReceiveFinished || s.receiveOutcome(rec.Ref.ID) == chapi.EventMigrationReceiveFinished {
		r.State = vmstate.ReceivedPaused
		return true
	}
	return false
}

// awaitingPromote reports whether rec is a received target that only
// Promote (resume) or DeleteMachine (discard) leaves: ReceivedPaused or
// Promoting. The caller holds rec's lock.
func (s *Server) awaitingPromote(rec *vmstate.Record) bool {
	if rec.Mode != subject.MigrationTarget || rec.Receive == nil || !s.receivedPaused(rec) {
		return false
	}
	return rec.Receive.State == vmstate.ReceivedPaused || rec.Receive.State == vmstate.Promoting
}

// PrepareMigration readies a MIGRATION_TARGET machine to receive the
// attempt attempt_id: its VMM is started and receives on migrate.sock,
// the tap descriptors of its own interfaces handed over; its target relay,
// a unit of its own, takes the router's connections, admits a source of
// that attempt only, and makes the VMM receive the guest paused
// (migration.RelayTarget); a one-time token is routed to it.
//
// A receiver is never replaced while it may hold the guest: a receive
// that finished, or one whose token was claimed while its VMM runs,
// returns the same endpoint for its attempt, and is CONFLICT for another.
// A waiting one (unclaimed, unexpired, its VMM and relay running) returns
// the same endpoint too, bound anew to the attempt named. Only a receiver
// whose VMM is gone, whose receive failed, or whose token expired
// unclaimed (or whose relay is gone) is replaced.
func (s *Server) PrepareMigration(ctx context.Context, req *machinev1alpha1.PrepareMigrationRequest) (*machinev1alpha1.PrepareMigrationResponse, error) {
	ref, attempt := req.GetRef(), req.GetAttemptId()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.use(ref)
	if err != nil {
		return nil, err
	}
	if rec.Mode != subject.MigrationTarget {
		return nil, eristatus.ModeConflict("machine %s is not a migration target", ref.GetId())
	}
	if err := checkAttempt(attempt); err != nil {
		return nil, err
	}
	spec, err := rec.MachineSpec()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	if err := s.refuseLive(spec); err != nil {
		return nil, err
	}
	id := rec.Ref.ID
	dir := s.store.Dir(id)
	if r := rec.Receive; r != nil {
		keep, err := s.keepReceiver(ctx, rec)
		if err != nil {
			return nil, err
		}
		switch {
		case keep && r.AttemptID == attempt:
			return &machinev1alpha1.PrepareMigrationResponse{Endpoint: r.Endpoint}, nil
		case keep && (r.Claimed || r.State != ""):
			return nil, eristatus.Conflict("machine %s received attempt %s, not %s", id, r.AttemptID, attempt)
		case keep:
			// Waiting: bound anew, unless a source claims it meanwhile.
			if err := migration.BindAttempt(dir, attempt); errors.Is(err, migration.ErrClaimed) {
				return nil, eristatus.Conflict("machine %s is receiving attempt %s, not %s", id, r.AttemptID, attempt)
			} else if err != nil {
				return nil, unavailable("machine %s: %v", id, err)
			}
			r.AttemptID = attempt
			if err := s.store.Save(rec); err != nil {
				return nil, unavailable("saving machine %s: %v", id, err)
			}
			return &machinev1alpha1.PrepareMigrationResponse{Endpoint: r.Endpoint}, nil
		}
	}

	conf, _, err := s.cfg.Migration.Files.Load()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	// A fresh receiver. Its relay goes first, so no claim comes while the
	// VMM is replaced.
	s.withdrawReceive(rec)
	s.stopBackground("recv/" + id)
	s.stopBackground("watch-recv/" + id)
	if err := s.cfg.Launcher.Kill(ctx, launcher.RelayID(id)); err != nil {
		return nil, unavailable("%v", err)
	}
	if err := s.cfg.Launcher.Kill(ctx, id); err != nil {
		return nil, unavailable("%v", err)
	}
	if err := removeFiles(dir, eventsFile, migrateSocket, migration.ClaimedFile, migration.ReceivedPausedFile, migration.StatusFile, migration.HandoffSocket); err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}
	if err := s.prepareDir(ctx, rec, spec); err != nil {
		return nil, unavailable("preparing machine %s: %v", id, err)
	}
	if err := migration.BindAttempt(dir, attempt); err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}
	rec.Guest = s.guest
	if err := s.startUnit(ctx, id, spec); err != nil {
		return nil, unavailable("starting machine %s: %v", id, err)
	}
	if err := s.checkVMMVersion(ctx, id); err != nil {
		return nil, err
	}
	data := chapi.ReceiveMigrationData{ReceiverURL: "unix:" + migrateSocket}
	var taps []*os.File
	for _, i := range spec.GetInterfaces() {
		t := i.GetDevice().GetTap()
		if t == nil {
			continue
		}
		files, err := tapdev.Open(t.GetName(), queues(t))
		if err != nil {
			tapdev.Close(taps)
			return nil, unavailable("interface %s: %v", i.GetName(), err)
		}
		taps = append(taps, files...)
		data.ExternalFds = append(data.ExternalFds, chapi.ExternalFdSet{
			Target: chapi.ExternalFdTarget{Net: &chapi.DeviceID{ID: interfaceID(i.GetName())}}, ExpectedFds: len(files),
		})
	}
	c := s.client(id)
	s.goBackground("recv/"+id, func(ctx context.Context) {
		defer tapdev.Close(taps)
		// The call returns when the migration ends; the outcome is read
		// from the event monitor (watchReceive).
		if err := c.ReceiveMigration(ctx, data, tapdev.Fds(taps)); err != nil && ctx.Err() == nil {
			s.log.Info("receive-migration ended", "id", id, "error", err)
		}
	})
	if err := s.waitSocket(ctx, id, filepath.Join(dir, migrateSocket)); err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}

	token, err := migration.NewToken()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	rec.Receive = &vmstate.Receive{
		Endpoint:  migration.FormatEndpoint(s.cfg.Migration.Advertise, token, s.guest),
		Expires:   time.Now().Add(s.cfg.Migration.TokenTTL).UTC(),
		AttemptID: attempt,
	}
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", id, err)
	}
	cfg := migration.RelayConfig{
		Role: migration.RoleTarget, TLS: conf,
		MachineID: rec.Ref.MachineID, Epoch: rec.Ref.Epoch, Socket: migrateSocket,
		TokenHash: migration.HashToken(token), Expires: rec.Receive.Expires,
	}
	if err := s.startRelay(ctx, id, cfg); err != nil {
		return nil, unavailable("machine %s: starting the relay: %v", id, err)
	}
	if err := s.waitSocket(ctx, launcher.RelayID(id), filepath.Join(dir, migration.HandoffSocket)); err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}
	s.cfg.Migration.Listener.Register(migration.HashToken(token), s.route(rec))
	endpoint := rec.Receive.Endpoint
	s.goBackground("watch-recv/"+id, func(ctx context.Context) { s.watchReceive(ctx, id, endpoint) })
	return &machinev1alpha1.PrepareMigrationResponse{Endpoint: endpoint}, nil
}

// keepReceiver decides whether rec's receiver stays (see
// PrepareMigration), recording what it learns: the outcome from the event
// monitor, the claim and the paused completion from the relay. The caller
// holds rec's lock.
func (s *Server) keepReceiver(ctx context.Context, rec *vmstate.Record) (bool, error) {
	r, id := rec.Receive, rec.Ref.ID
	before := *r
	claimed := s.claimed(rec)
	received := s.receivedPaused(rec)
	// The watcher records the outcome a poll late: read the event monitor
	// too.
	if r.Outcome == "" {
		if outcome := s.receiveOutcome(id); outcome != "" {
			r.Outcome = outcome
			s.withdrawReceive(rec)
		}
	}
	if *r != before {
		if err := s.store.Save(rec); err != nil {
			return false, unavailable("saving machine %s: %v", id, err)
		}
	}
	if received {
		// The VMM holds the guest, or held it: never replaced.
		return true, nil
	}
	if r.Outcome == chapi.EventMigrationReceiveFailed {
		return false, nil
	}
	vmm, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return false, unavailable("%v", err)
	}
	if vmm.State != launcher.Running {
		return false, nil
	}
	if claimed {
		// Receiving: never torn down.
		return true, nil
	}
	relay, err := s.cfg.Launcher.Status(ctx, launcher.RelayID(id))
	if err != nil {
		return false, unavailable("%v", err)
	}
	// Waiting. A token that expired can no longer be claimed: the relay
	// refuses it.
	return relay.State == launcher.Running && time.Now().Before(r.Expires), nil
}

// receiveOutcome is machine id's receive outcome as its event monitor
// shows it, or "".
func (s *Server) receiveOutcome(id string) string {
	events, err := chapi.ReadEvents(filepath.Join(s.store.Dir(id), eventsFile))
	if err != nil {
		return ""
	}
	return chapi.LastOf(events, 0, chapi.EventMigrationReceiveFinished, chapi.EventMigrationReceiveFailed)
}

// recordReceive records a receive's outcome. A finished receive is
// ReceivedPaused: the relay's paused completion left the guest paused in
// its VMM, and only Promote resumes it; the machine is neither Created
// nor Booted until then. The token is withdrawn either way. The caller
// holds rec's lock.
func (s *Server) recordReceive(rec *vmstate.Record, outcome string) error {
	rec.Receive.Outcome = outcome
	s.receivedPaused(rec)
	s.withdrawReceive(rec)
	return s.store.Save(rec)
}

// watchReceive records the outcome of the receive whose endpoint is
// endpoint from the event monitor: a received VM is ReceivedPaused; a
// failed one waits for another PrepareMigration. It never records for
// another receiver (a newer PrepareMigration's), and tries a record it
// cannot read or save again.
func (s *Server) watchReceive(ctx context.Context, id, endpoint string) {
	claimed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
		if !claimed {
			claimed = s.noteClaim(ctx, id, endpoint)
		}
		outcome := s.receiveOutcome(id)
		if outcome == "" {
			st, err := s.cfg.Launcher.Status(ctx, id)
			if err != nil || st.State == launcher.Running {
				continue
			}
			// The VMM is gone. Its file is final now: read it once more.
			if outcome = s.receiveOutcome(id); outcome == "" {
				outcome = chapi.EventMigrationReceiveFailed
			}
		}
		if s.applyReceive(ctx, id, endpoint, outcome) {
			return
		}
	}
}

// noteClaim records the claim of the token of endpoint, once the target
// relay recorded it, and unroutes the token. It reports whether the claim
// is recorded (or the receive is another's).
func (s *Server) noteClaim(ctx context.Context, id, endpoint string) bool {
	if _, err := os.Stat(filepath.Join(s.store.Dir(id), migration.ClaimedFile)); err != nil {
		return false
	}
	unlock := s.lock(id)
	defer unlock()
	if ctx.Err() != nil {
		return true
	}
	rec, err := s.store.Load(id)
	if err != nil || rec.Receive == nil || rec.Receive.Endpoint != endpoint {
		return errors.Is(err, vmstate.ErrNoRecord)
	}
	s.withdrawReceive(rec)
	if rec.Receive.Claimed {
		return true
	}
	rec.Receive.Claimed = true
	if err := s.store.Save(rec); err != nil {
		s.log.Warn("saving a claim", "id", id, "error", err)
		return false
	}
	return true
}

// applyReceive records outcome for the receive of endpoint; it reports
// whether the watch is over.
func (s *Server) applyReceive(ctx context.Context, id, endpoint, outcome string) bool {
	unlock := s.lock(id)
	defer unlock()
	if ctx.Err() != nil {
		// Replaced (or deleted) while it waited for the lock.
		return true
	}
	rec, err := s.store.Load(id)
	switch {
	case errors.Is(err, vmstate.ErrNoRecord):
		return true
	case err != nil:
		s.log.Warn("reading a receiving machine", "id", id, "error", err)
		return false
	case rec.Receive == nil || rec.Receive.Endpoint != endpoint || rec.Receive.Outcome != "":
		return true
	}
	if err := s.recordReceive(rec, outcome); err != nil {
		s.log.Error("saving a received migration", "id", id, "error", err)
		return false
	}
	return true
}

// Promote finalizes a migration on this host: the received guest is
// resumed, the target becomes the active holder and the machine ACTIVE
// (ERI MachineRuntime.Promote, paused receive). The request must name the
// attempt the target received (INVALID_ARGUMENT without one, CONFLICT for
// another) and the target's machine_id and epoch (CONFLICT).
//
// The promotion is a durable state machine: ReceivedPaused → Promoting
// (persisted before the resume) → vm.resume → Promoted (persisted, with
// the promotion's evidence) → OK. A repeated Promote decides from that
// state and the VMM's, never from vm.resume's answer (cloud-hypervisor
// refuses a second resume): Promoting with the guest paused resumes it,
// with the guest running confirms without a second resume; Promoted
// answers OK. A VMM that ended, or holds no VM, lost the guest: the
// receive turns Lost and the answer is EXECUTION_STATE_LOST, never OK. A
// VMM that does not answer (or is frozen) is UNAVAILABLE. A machine
// without a record is OK only with the evidence that this machine,
// epoch and attempt reached Promoted (after DeleteMachine of the promoted
// machine), and EXECUTION_STATE_LOST otherwise.
//
// Nothing else resumes a received guest: not the receive, GetMachine,
// ListMachines, UpdatePower (PROMOTION_REQUIRED), DeleteMachine, nor a
// restart of the provider, which only observes.
func (s *Server) Promote(ctx context.Context, req *machinev1alpha1.PromoteRequest) (*machinev1alpha1.PromoteResponse, error) {
	ref, attempt := req.GetRef(), req.GetAttemptId()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	if err := checkAttempt(attempt); err != nil {
		return nil, err
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.store.Load(ref.GetId())
	if errors.Is(err, vmstate.ErrNoRecord) {
		return s.promotedBefore(ref, attempt)
	}
	if err != nil {
		return nil, unavailable("reading machine %s: %v", ref.GetId(), err)
	}
	if rec.Ref.MachineID != ref.GetMachineId() || rec.Ref.Epoch != ref.GetEpoch() {
		return nil, eristatus.Conflict("machine %s is %s at epoch %d", ref.GetId(), rec.Ref.MachineID, rec.Ref.Epoch)
	}
	r := rec.Receive
	if r == nil {
		if rec.Mode == subject.MigrationTarget {
			return nil, failedPrecondition("machine %s has not been prepared for a migration", ref.GetId())
		}
		return nil, eristatus.ModeConflict("machine %s received no migration", ref.GetId())
	}
	if r.AttemptID != attempt {
		return nil, eristatus.Conflict("machine %s receives attempt %s, not %s", ref.GetId(), r.AttemptID, attempt)
	}
	if rec.Mode != subject.MigrationTarget {
		// Promoted: OK while its VMM still holds the guest, without a
		// resume.
		if err := s.executionExists(ctx, rec); err != nil {
			return nil, err
		}
		if err := s.withSubject(ref.GetMachineId(), func(t *subject.Tracker) error { return t.Promote(ref.GetMachineId(), ref.GetEpoch()) }); err != nil {
			return nil, err
		}
		if err := s.store.SavePromotion(rec.Ref.ID, promotionOf(rec)); err != nil {
			return nil, unavailable("machine %s: recording its promotion: %v", rec.Ref.ID, err)
		}
		return &machinev1alpha1.PromoteResponse{Machine: s.observe(ctx, rec)}, nil
	}
	before := *r
	received := s.receivedPaused(rec)
	if *r != before {
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	switch {
	case !received:
		return nil, failedPrecondition("machine %s has not received attempt %s", ref.GetId(), attempt)
	case r.State == vmstate.Lost:
		return nil, eristatus.ExecutionStateLost("machine %s: its VMM ended before the promotion, and the received guest with it", ref.GetId())
	}
	return s.promoteReceived(ctx, rec)
}

// promotedBefore is Promote of a machine without a record: OK only with
// the evidence that its machine, epoch and attempt reached Promoted here.
func (s *Server) promotedBefore(ref *machinev1alpha1.MachineRef, attempt string) (*machinev1alpha1.PromoteResponse, error) {
	if !vmstate.ValidID(ref.GetId()) {
		return nil, eristatus.ExecutionStateLost("machine %s: the host has no record of it", ref.GetId())
	}
	p, ok, err := s.store.LoadPromotion(ref.GetId())
	if err != nil {
		return nil, unavailable("machine %s: reading the promotions: %v", ref.GetId(), err)
	}
	if !ok || p != (vmstate.Promotion{MachineID: ref.GetMachineId(), Epoch: ref.GetEpoch(), Attempt: attempt}) {
		return nil, eristatus.ExecutionStateLost("machine %s: the host has no record of it, and no evidence that it was promoted", ref.GetId())
	}
	if err := s.withSubject(ref.GetMachineId(), func(t *subject.Tracker) error { return t.Promote(ref.GetMachineId(), ref.GetEpoch()) }); err != nil {
		return nil, err
	}
	return &machinev1alpha1.PromoteResponse{}, nil
}

// promotionOf is rec's promotion evidence.
func promotionOf(rec *vmstate.Record) vmstate.Promotion {
	return vmstate.Promotion{MachineID: rec.Ref.MachineID, Epoch: rec.Ref.Epoch, Attempt: rec.Receive.AttemptID}
}

// promoteReceived runs the promotion of rec, a received target
// (ReceivedPaused or Promoting; see Promote). The caller holds rec's
// lock.
func (s *Server) promoteReceived(ctx context.Context, rec *vmstate.Record) (*machinev1alpha1.PromoteResponse, error) {
	id, r := rec.Ref.ID, rec.Receive
	// The epoch first: a superseded or fenced target is refused before its
	// guest runs.
	if err := s.withSubject(rec.Ref.MachineID, func(t *subject.Tracker) error { return t.Use(rec.Ref.MachineID, id, rec.Ref.Epoch) }); err != nil {
		return nil, err
	}
	info, err := s.receivedVM(ctx, rec)
	if err != nil {
		return nil, err
	}
	// Its VMM opened the disks as the source's configuration, which it took
	// over, says. That it is not known keeps no guest from its promotion.
	if spec, err := rec.MachineSpec(); err == nil {
		err = s.noteDisks(ctx, s.client(id), rec, spec, info)
		if err != nil {
			s.log.Warn("how a promoted machine's disks were opened is not known", "id", id, "error", err)
		}
	}
	if r.State == vmstate.ReceivedPaused {
		r.State = vmstate.Promoting
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", id, err)
		}
	}
	if err := s.promoteHookAt(id, false); err != nil {
		return nil, err
	}
	switch info.State {
	case chapi.StatePaused:
		// The one authorized resume.
		c := s.client(id)
		if err := c.Resume(ctx); err != nil {
			// Its answer may be lost, or the guest resumed by an earlier
			// Promote whose answer was: the VMM's state decides.
			if after, ierr := c.Info(ctx); ierr != nil || after.State != chapi.StateRunning {
				return nil, unavailable("resuming machine %s: %v", id, err)
			}
		}
	case chapi.StateRunning, chapi.StateShutdown:
		// Resumed by an earlier Promote (Shutdown: the guest ran, then
		// powered off): confirmed, no second resume.
	default:
		return nil, s.loseReceived(rec, "its VMM holds the VM "+info.State+", not the received guest")
	}
	if err := s.promoteHookAt(id, true); err != nil {
		return nil, err
	}
	if err := s.withSubject(rec.Ref.MachineID, func(t *subject.Tracker) error { return t.Promote(rec.Ref.MachineID, rec.Ref.Epoch) }); err != nil {
		return nil, err
	}
	s.withdrawReceive(rec)
	s.stopBackground("watch-recv/" + id)
	rec.Created, rec.Booted = true, true
	rec.Mode = subject.Active
	r.State = vmstate.Promoted
	s.beginDriverHistory(rec)
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", id, err)
	}
	if err := s.store.SavePromotion(id, promotionOf(rec)); err != nil {
		return nil, unavailable("machine %s: recording its promotion: %v", id, err)
	}
	return &machinev1alpha1.PromoteResponse{Machine: s.observe(ctx, rec)}, nil
}

// receivedVM observes rec's received guest in its VMM: a VMM that ended or
// holds no VM lost it (the receive turns Lost: EXECUTION_STATE_LOST); one
// that does not answer, or is frozen, is UNAVAILABLE.
func (s *Server) receivedVM(ctx context.Context, rec *vmstate.Record) (*chapi.VmInfo, error) {
	id := rec.Ref.ID
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}
	if st.State != launcher.Running {
		return nil, s.loseReceived(rec, "its VMM ended ("+exitString(st)+")")
	}
	if st.Frozen {
		return nil, unavailable("machine %s: its VMM is frozen and answers nothing", id)
	}
	info, err := s.client(id).Info(ctx)
	switch {
	case errors.Is(err, chapi.ErrNotCreated):
		return nil, s.loseReceived(rec, "its VMM holds no VM")
	case err != nil:
		return nil, unavailable("machine %s: its VMM does not answer: %v", id, err)
	}
	return info, nil
}

// recordLost records rec's received guest Lost.
func (s *Server) recordLost(rec *vmstate.Record) error {
	rec.Receive.State = vmstate.Lost
	return s.store.Save(rec)
}

// loseReceived records rec's received guest Lost, and returns the
// EXECUTION_STATE_LOST to answer.
func (s *Server) loseReceived(rec *vmstate.Record, why string) error {
	if err := s.recordLost(rec); err != nil {
		return unavailable("saving machine %s: %v", rec.Ref.ID, err)
	}
	return eristatus.ExecutionStateLost("machine %s: %s, and the received guest with it", rec.Ref.ID, why)
}

// promoteHookAt runs the test hook (promoteHook) at a point of the
// promotion: an error ends the Promote there, UNAVAILABLE, as a crash of
// the provider would.
func (s *Server) promoteHookAt(id string, resumed bool) error {
	if s.promoteHook == nil {
		return nil
	}
	if err := s.promoteHook(id, resumed); err != nil {
		return status.Errorf(codes.Unavailable, "machine %s: %v", id, err)
	}
	return nil
}

// receiveState is rec's receive as the ERI shows it, from the record and
// what the relay and the VMM recorded, and the VMM unit's status st. The
// caller holds rec's lock.
func (s *Server) receiveState(rec *vmstate.Record, st launcher.Status, stOK bool) machinev1alpha1.MigrationReceiveState {
	r := rec.Receive
	gone := stOK && st.State != launcher.Running
	switch {
	case r.State == vmstate.Promoted:
		return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PROMOTED
	case r.State == vmstate.Lost:
		return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_LOST
	case s.receivedPaused(rec) && gone:
		return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_LOST
	case r.State == vmstate.Promoting:
		return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PROMOTING
	case r.State == vmstate.ReceivedPaused:
		return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_RECEIVED_PAUSED
	case s.claimed(rec):
		return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_RECEIVING
	}
	return machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PREPARING
}

// observeTarget fills m, the observation of rec, a migration target: its
// receive, and PAUSED while the received guest waits for Promote (RUNNING
// once a Promote resumed it), TERMINATED once its VMM lost it, and
// AWAITING_MIGRATION before. It never asks a receiving VMM, which answers
// no call until the migration ends, and never resumes anything.
func (s *Server) observeTarget(ctx context.Context, rec *vmstate.Record, m *machinev1alpha1.Machine) {
	m.State = machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION
	r := rec.Receive
	if r == nil {
		return
	}
	var st launcher.Status
	stOK := false
	if s.receivedPaused(rec) {
		var err error
		st, err = s.cfg.Launcher.Status(ctx, rec.Ref.ID)
		stOK = err == nil
	}
	state := s.receiveState(rec, st, stOK)
	m.Receive = &machinev1alpha1.MigrationReceive{State: state, AttemptId: r.AttemptID}
	switch state {
	case machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_LOST:
		m.State, m.ExecutionState = machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED, machinev1alpha1.ExecutionState_EXECUTION_STATE_LOST
	case machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_RECEIVED_PAUSED:
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_PAUSED
	case machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PROMOTING:
		// The resume may have been issued: the VMM tells.
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_PAUSED
		if stOK && !st.Frozen {
			if info, err := s.client(rec.Ref.ID).Info(ctx); err == nil && info.State == chapi.StateRunning {
				m.State, m.Power = machinev1alpha1.MachineState_MACHINE_STATE_RUNNING, machinev1alpha1.Power_POWER_ON
			}
		}
	}
}

// refusePromotionRequired refuses UpdatePower of a received target:
// only Promote (resume) or DeleteMachine (discard) leaves its received
// state. The caller holds rec's lock.
func (s *Server) refusePromotionRequired(rec *vmstate.Record) error {
	if !s.awaitingPromote(rec) {
		return nil
	}
	return eristatus.PromotionRequired("machine %s holds a received migration (%s of attempt %s): only Promote resumes it", rec.Ref.ID, strings.ToLower(rec.Receive.State), rec.Receive.AttemptID)
}

// executionExists checks that rec's execution state exists: its VMM unit
// runs and holds a VM. A unit that ended, or a VMM without a VM, lost it:
// EXECUTION_STATE_LOST. A launcher or VMM that does not answer proves
// nothing: UNAVAILABLE, to retry.
func (s *Server) executionExists(ctx context.Context, rec *vmstate.Record) error {
	id := rec.Ref.ID
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return unavailable("machine %s: %v", id, err)
	}
	if st.State != launcher.Running {
		return eristatus.ExecutionStateLost("machine %s: its VMM ended (%s), and its execution state with it", id, exitString(st))
	}
	if st.Frozen {
		// A frozen VMM answers nothing; it holds its VM.
		return nil
	}
	_, err = s.client(id).Info(ctx)
	switch {
	case errors.Is(err, chapi.ErrNotCreated):
		return eristatus.ExecutionStateLost("machine %s: its VMM holds no VM", id)
	case err != nil:
		return unavailable("machine %s: its VMM does not answer: %v", id, err)
	}
	return nil
}
