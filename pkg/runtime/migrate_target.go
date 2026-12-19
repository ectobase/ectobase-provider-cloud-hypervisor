// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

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

// refuseLive checks that this host and the machine can live-migrate.
func (s *Server) refuseLive(spec *machinev1alpha1.MachineSpec) error {
	if s.cfg.Migration == nil {
		return eristatus.Unsupported("live migration is disabled on this host")
	}
	if why := s.freezerProblem(); why != "" {
		return eristatus.Unsupported("live migration is unavailable on this host: the cgroup freezer does not work (%s)", why)
	}
	if why := liveRefusal(spec); why != "" {
		return eristatus.Unsupported("%s", why)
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

// PrepareMigration readies a MIGRATION_TARGET machine to receive: its VMM
// is started and receives on migrate.sock, the tap descriptors of its own
// interfaces handed over; its target relay, a unit of its own, takes the
// router's connections, and a one-time token is routed to it.
//
// A receiver is never replaced while it may hold the guest: a receive
// that finished, or one whose token was claimed while its VMM runs,
// returns the same endpoint. So does a waiting one (unclaimed, unexpired,
// its VMM and relay running). Only a receiver whose VMM is gone, whose
// receive failed, or whose token expired unclaimed (or whose relay is
// gone) is replaced.
func (s *Server) PrepareMigration(ctx context.Context, req *machinev1alpha1.PrepareMigrationRequest) (*machinev1alpha1.PrepareMigrationResponse, error) {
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
	if rec.Mode != subject.MigrationTarget {
		return nil, eristatus.ModeConflict("machine %s is not a migration target", ref.GetId())
	}
	spec, err := rec.MachineSpec()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	if err := s.refuseLive(spec); err != nil {
		return nil, err
	}
	id := rec.Ref.ID
	if r := rec.Receive; r != nil {
		keep, err := s.keepReceiver(ctx, rec)
		if err != nil {
			return nil, err
		}
		if keep {
			return &machinev1alpha1.PrepareMigrationResponse{Endpoint: r.Endpoint}, nil
		}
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
	dir := s.store.Dir(id)
	if err := removeFiles(dir, eventsFile, migrateSocket, migration.ClaimedFile, migration.StatusFile, migration.HandoffSocket); err != nil {
		return nil, unavailable("machine %s: %v", id, err)
	}
	if err := s.prepareDir(ctx, rec, spec); err != nil {
		return nil, statusOr(err, "preparing machine %s: %v", id, err)
	}
	if err := s.startUnit(ctx, id, spec); err != nil {
		return nil, unavailable("starting machine %s: %v", id, err)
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
		Endpoint: migration.FormatEndpoint(s.cfg.Migration.Advertise, token),
		Expires:  time.Now().Add(s.cfg.Migration.TokenTTL).UTC(),
	}
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", id, err)
	}
	m := s.cfg.Migration
	cfg := migration.RelayConfig{
		Role: migration.RoleTarget, CA: m.CA, Cert: m.Cert, Key: m.Key,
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
// monitor, the claim from the relay. The caller holds rec's lock.
func (s *Server) keepReceiver(ctx context.Context, rec *vmstate.Record) (bool, error) {
	r, id := rec.Receive, rec.Ref.ID
	wasClaimed := r.Claimed
	claimed := s.claimed(rec)
	// The watcher records the outcome a poll late: read the event monitor
	// too.
	if r.Outcome == "" {
		if outcome := s.receiveOutcome(id); outcome != "" {
			if err := s.recordReceive(rec, outcome); err != nil {
				return false, unavailable("saving machine %s: %v", id, err)
			}
		}
	}
	if claimed && !wasClaimed {
		if err := s.store.Save(rec); err != nil {
			return false, unavailable("saving machine %s: %v", id, err)
		}
	}
	switch r.Outcome {
	case chapi.EventMigrationReceiveFinished:
		return true, nil
	case chapi.EventMigrationReceiveFailed:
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

// recordReceive records a receive's outcome: a received VM is Created and
// runs. The token is withdrawn either way. The caller holds rec's lock.
func (s *Server) recordReceive(rec *vmstate.Record, outcome string) error {
	rec.Receive.Outcome = outcome
	if outcome == chapi.EventMigrationReceiveFinished {
		// It booted on the source.
		rec.Created, rec.Booted = true, true
	}
	s.withdrawReceive(rec)
	return s.store.Save(rec)
}

// watchReceive records the outcome of the receive whose endpoint is
// endpoint from the event monitor: a received VM is Created and runs; a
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

// Promote finalizes a migration on this host: the target becomes the
// active holder and the machine ACTIVE. It needs the receive finished,
// as recorded or as the event monitor shows it: a target that has not
// received the guest is never promoted (FAILED_PRECONDITION). Promote of
// a machine already promoted is a no-op, even after it was deleted (then
// without a machine).
func (s *Server) Promote(ctx context.Context, req *machinev1alpha1.PromoteRequest) (*machinev1alpha1.PromoteResponse, error) {
	ref := req.GetRef()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.store.Load(ref.GetId())
	if err != nil && !errors.Is(err, vmstate.ErrNoRecord) {
		return nil, unavailable("reading machine %s: %v", ref.GetId(), err)
	}
	if rec != nil && (rec.Ref.MachineID != ref.GetMachineId() || rec.Ref.Epoch != ref.GetEpoch()) {
		return nil, eristatus.Conflict("machine %s is %s at epoch %d", ref.GetId(), rec.Ref.MachineID, rec.Ref.Epoch)
	}
	if rec != nil && rec.Mode == subject.MigrationTarget {
		outcome := ""
		if r := rec.Receive; r != nil {
			outcome = r.Outcome
			if outcome == "" {
				// The source may report SUCCEEDED before the watcher
				// recorded the receive.
				outcome = s.receiveOutcome(rec.Ref.ID)
			}
		}
		if outcome != chapi.EventMigrationReceiveFinished {
			return nil, failedPrecondition("machine %s has not received its migration", ref.GetId())
		}
	}
	if rec != nil {
		// A received event, or an earlier Promote, is no evidence that the
		// guest exists now: its VMM must still hold it.
		if err := s.executionExists(ctx, rec); err != nil {
			return nil, err
		}
	}
	if err := s.withSubject(ref.GetMachineId(), func(t *subject.Tracker) error { return t.Promote(ref.GetMachineId(), ref.GetEpoch()) }); err != nil {
		return nil, err
	}
	if rec == nil {
		return &machinev1alpha1.PromoteResponse{}, nil
	}
	if rec.Mode == subject.MigrationTarget {
		s.withdrawReceive(rec)
		s.stopBackground("watch-recv/" + rec.Ref.ID)
		rec.Created, rec.Booted = true, true
		// The token is spent and the receive over: nothing is routed or
		// watched again.
		rec.Receive = nil
		rec.Mode = subject.Active
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	return &machinev1alpha1.PromoteResponse{Machine: s.observe(ctx, rec)}, nil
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
