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
	if why := liveRefusal(spec); why != "" {
		return eristatus.Unsupported("%s", why)
	}
	return nil
}

// relayTarget is what the relay listener connects a claim of rec's token
// to.
func (s *Server) relayTarget(rec *vmstate.Record) migration.Target {
	return migration.Target{
		Socket:    filepath.Join(s.store.Dir(rec.Ref.ID), migrateSocket),
		Expires:   rec.Receive.Expires,
		MachineID: rec.Ref.MachineID,
		Epoch:     rec.Ref.Epoch,
	}
}

// PrepareMigration readies a MIGRATION_TARGET machine to receive: its VMM
// is started and receives on migrate.sock, the tap descriptors of its own
// interfaces handed over, and a one-time token is registered with the
// relay listener. A receiver that is still waiting, or that received, is
// returned as it is; a failed or spent one is replaced.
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
		// The watcher records the outcome a poll late: a receive that has
		// finished must never be torn down, so read the event monitor too.
		if r.Outcome == "" {
			if outcome := s.receiveOutcome(id); outcome != "" {
				if err := s.recordReceive(rec, outcome); err != nil {
					return nil, unavailable("saving machine %s: %v", id, err)
				}
			}
		}
		if r.Outcome == chapi.EventMigrationReceiveFinished {
			return &machinev1alpha1.PrepareMigrationResponse{Endpoint: r.Endpoint}, nil
		}
		st, err := s.cfg.Launcher.Status(ctx, id)
		if err != nil {
			return nil, unavailable("%v", err)
		}
		_, token, _ := migration.ParseEndpoint(r.Endpoint)
		// Waiting: no source has claimed the token yet.
		if r.Outcome == "" && s.cfg.Migration.Listener.Pending(migration.HashToken(token)) && st.State == launcher.Running {
			return &machinev1alpha1.PrepareMigrationResponse{Endpoint: r.Endpoint}, nil
		}
	}

	// A fresh receiver.
	s.withdrawReceive(rec)
	s.stopBackground("recv/" + id)
	s.stopBackground("watch-recv/" + id)
	if err := s.cfg.Launcher.Kill(ctx, id); err != nil {
		return nil, unavailable("%v", err)
	}
	dir := s.store.Dir(id)
	for _, f := range []string{eventsFile, migrateSocket} {
		_ = os.Remove(filepath.Join(dir, f))
	}
	if err := s.prepareDir(ctx, rec, spec); err != nil {
		return nil, unavailable("preparing machine %s: %v", id, err)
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
	sock := filepath.Join(dir, migrateSocket)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, unavailable("machine %s: the VMM does not listen on %s", id, migrateSocket)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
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
	s.cfg.Migration.Listener.Register(migration.HashToken(token), s.relayTarget(rec))
	s.goBackground("watch-recv/"+id, func(ctx context.Context) { s.watchReceive(ctx, id) })
	return &machinev1alpha1.PrepareMigrationResponse{Endpoint: rec.Receive.Endpoint}, nil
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

// watchReceive records a receive's outcome from the event monitor: a
// received VM is Created and runs; a failed one waits for another
// PrepareMigration.
func (s *Server) watchReceive(ctx context.Context, id string) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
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
		unlock := s.lock(id)
		rec, err := s.store.Load(id)
		if err == nil && rec.Receive != nil && rec.Receive.Outcome == "" {
			if err := s.recordReceive(rec, outcome); err != nil {
				s.log.Error("saving a received migration", "id", id, "error", err)
			}
		}
		unlock()
		return
	}
}

// Promote finalizes a migration on this host: the target becomes the
// active holder and the machine ACTIVE. Promote of a machine already
// promoted is a no-op, even after it was deleted (then without a machine).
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
	if err := s.withSubject(ref.GetMachineId(), func(t *subject.Tracker) error { return t.Promote(ref.GetMachineId(), ref.GetEpoch()) }); err != nil {
		return nil, err
	}
	if rec == nil {
		return &machinev1alpha1.PromoteResponse{}, nil
	}
	if rec.Mode == subject.MigrationTarget {
		// The source may report SUCCEEDED before the watcher recorded the
		// receive: take it from the event monitor.
		if r := rec.Receive; r != nil && r.Outcome == "" {
			if outcome := s.receiveOutcome(rec.Ref.ID); outcome != "" {
				r.Outcome = outcome
				rec.Created = outcome == chapi.EventMigrationReceiveFinished
			}
		}
		s.withdrawReceive(rec)
		rec.Mode = subject.Active
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	return &machinev1alpha1.PromoteResponse{Machine: s.observe(ctx, rec)}, nil
}
