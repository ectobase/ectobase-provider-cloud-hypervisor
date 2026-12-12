// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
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

// eventGrace is how long the source waits for an outcome event after the
// VMM said it has no migration: its event monitor writes the file from a
// thread of its own.
var eventGrace = time.Second

// relayAcceptTimeout bounds the wait for the VMM to connect to relay.sock.
var relayAcceptTimeout = 30 * time.Second

// Migrate starts sending an ACTIVE machine to a target endpoint: the
// source dials the target's relay, presents the token, and relays its
// VMM's vm.send-migration stream. A running migration to the same
// endpoint, or a succeeded one, is returned as it is; one to another
// endpoint is CONFLICT.
func (s *Server) Migrate(ctx context.Context, req *machinev1alpha1.MigrateRequest) (*machinev1alpha1.MigrateResponse, error) {
	endpoint := req.GetTargetEndpoint()
	if endpoint == "" {
		return nil, status.Error(codes.InvalidArgument, "Migrate needs a target endpoint")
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
	if m := rec.Migration; m != nil {
		same := m.TargetEndpoint == endpoint
		switch m.Phase {
		case phaseRunning:
			if !same {
				return nil, eristatus.Conflict("machine %s is already migrating to another endpoint", ref.GetId())
			}
			return &machinev1alpha1.MigrateResponse{Migration: migrationStatus(m)}, nil
		case phaseSucceeded:
			if same {
				return &machinev1alpha1.MigrateResponse{Migration: migrationStatus(m)}, nil
			}
		}
	}
	if _, _, err := migration.ParseEndpoint(endpoint); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	id := rec.Ref.ID
	if !rec.Created {
		return nil, failedPrecondition("machine %s is not running", id)
	}
	if st, err := s.cfg.Launcher.Status(ctx, id); err != nil || st.State != launcher.Running {
		return nil, failedPrecondition("machine %s is not running", id)
	}
	if info, err := s.client(id).Info(ctx); err != nil || info.State != chapi.StateRunning {
		return nil, failedPrecondition("machine %s is not running", id)
	}
	events, err := chapi.ReadEvents(filepath.Join(s.store.Dir(id), eventsFile))
	if err != nil {
		return nil, unavailable("%v", err)
	}
	rec.Migration = &vmstate.Migration{Phase: phaseRunning, TargetEndpoint: endpoint, EventsFrom: len(events)}
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", id, err)
	}
	machineID := rec.Ref.MachineID
	s.goBackground("send/"+id, func(ctx context.Context) { s.send(ctx, id, machineID, endpoint) })
	return &machinev1alpha1.MigrateResponse{Migration: migrationStatus(rec.Migration)}, nil
}

// send relays machine id's migration to endpoint and records its outcome.
func (s *Server) send(ctx context.Context, id, machineID, endpoint string) {
	remote, err := migration.Dial(ctx, endpoint, machineID, s.cfg.Migration.ClientTLS)
	if err != nil {
		s.endUnsent(id, err.Error())
		return
	}
	if s.relayHook != nil {
		remote = s.relayHook(remote)
	}
	defer func() { _ = remote.Close() }()
	sock := filepath.Join(s.store.Dir(id), relaySocket)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		s.endUnsent(id, err.Error())
		return
	}
	defer func() { _ = ln.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	if s.cancelRequested(id) {
		s.endUnsent(id, msgCancelled)
		return
	}
	c := s.client(id)
	// probe: whether the VMM migrates is not known, so the watch asks it.
	probe := false
	if err := c.SendMigration(ctx, chapi.SendMigrationData{DestinationURL: "unix:" + relaySocket}); err != nil {
		if e := (*chapi.APIError)(nil); errors.As(err, &e) {
			// The VMM refused: nothing was sent.
			s.endUnsent(id, err.Error())
			return
		}
		// The VMM may have started the send before the call failed.
		s.log.Warn("send-migration", "id", id, "error", err)
		probe = true
	}
	if s.cancelRequested(id) {
		// CancelMigration may have come before the VMM migrated.
		_ = c.CancelMigration(ctx)
	}
	_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(relayAcceptTimeout))
	if vmm, err := ln.Accept(); err == nil {
		go migration.Splice(vmm, remote)
	} else {
		probe = true
	}
	s.watchSend(ctx, id, probe)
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
// sendOutcome reads it from the VMM. probe: nothing (any more) relays the
// stream, or whether the VMM migrates is not known.
func (s *Server) watchSend(ctx context.Context, id string, probe bool) {
	for {
		unlock := s.lock(id)
		rec, err := s.store.Load(id)
		unlock()
		if err != nil || rec.Migration == nil || rec.Migration.Phase != phaseRunning {
			return
		}
		if phase, message := s.sendOutcome(ctx, id, rec.Migration, probe); phase != "" {
			s.finishSend(id, phase, message)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// sendOutcome is the outcome of machine id's running migration m as its
// VMM tells it, or "" while it runs. It never guesses:
//   - SUCCEEDED on the VMM's migration-finished event, or on the VMM's
//     clean exit after the send started: the VMM exits 0 after a finished
//     send, and its event monitor thread may not have written the event
//     by then. The provider never stops a VMM with SIGTERM.
//   - CANCELLED only while the VMM runs the guest, has no migration left,
//     and CancelMigration asked for it.
//   - FAILED when the VMM failed or cancelled the send (or never ran it)
//     and holds the VM, or when it is gone without having finished.
//
// While the VMM still migrates it is "". With probe, nothing relays the
// stream any more (a restart), or the send's start is not known: the VMM
// is asked to cancel, which also tells whether it migrates (409 when not).
func (s *Server) sendOutcome(ctx context.Context, id string, m *vmstate.Migration, probe bool) (phase, message string) {
	path := filepath.Join(s.store.Dir(id), eventsFile)
	read := func() (last string, started bool) {
		events, err := chapi.ReadEvents(path)
		if err != nil {
			s.log.Warn("reading the event monitor", "id", id, "error", err)
		}
		return chapi.LastOf(events, m.EventsFrom, chapi.EventMigrationFinished, chapi.EventMigrationFailed, chapi.EventMigrationCancelled),
			chapi.LastOf(events, m.EventsFrom, eventMigrationStarting) != ""
	}
	last, _ := read()
	if last == chapi.EventMigrationFinished {
		return phaseSucceeded, ""
	}
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return "", ""
	}
	if st.State != launcher.Running {
		// The VMM is gone and its file final: read it once more.
		last, started := read()
		switch {
		case last == chapi.EventMigrationFinished:
			return phaseSucceeded, ""
		case last == "" && started && st.State == launcher.Exited && st.ExitCode == 0 && st.Signal == 0:
			return phaseSucceeded, "the VMM exited cleanly after the send, as it does once the migration finished"
		}
		return phaseFailed, fmt.Sprintf("the VMM exited during the migration (%s)", exitString(st))
	}
	if last == "" && !probe {
		return "", ""
	}
	// Ask the VMM whether it still migrates. A cancel is harmless here: the
	// send has ended, or nothing relays it.
	c := s.client(id)
	err = c.CancelMigration(ctx)
	if e := (*chapi.APIError)(nil); !errors.As(err, &e) || e.Status != http.StatusConflict {
		// Still migrating (or no answer): wait for the VMM's outcome.
		return "", ""
	}
	if last == "" {
		// No migration, and no outcome yet: the event of a send that just
		// ended may still be on its way to the file.
		select {
		case <-ctx.Done():
			return "", ""
		case <-time.After(eventGrace):
		}
		if last, _ = read(); last == chapi.EventMigrationFinished {
			return phaseSucceeded, ""
		}
	}
	info, err := c.Info(ctx)
	if err != nil {
		// No VM (a finished send, the VMM exiting) or no answer: the unit
		// decides at the next look.
		return "", ""
	}
	why := "the VMM failed the migration"
	switch {
	case last == chapi.EventMigrationCancelled && !m.CancelRequested:
		why = "the VMM cancelled the migration: its relay was lost"
	case last == chapi.EventMigrationCancelled:
		why = msgCancelled
	case last == "":
		why = "the VMM is not migrating: the send never started, or its relay was lost"
	}
	if info.State != chapi.StateRunning {
		return phaseFailed, fmt.Sprintf("%s; the VM is %s", why, info.State)
	}
	if m.CancelRequested {
		return phaseCancelled, msgCancelled
	}
	return phaseFailed, why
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

// endUnsent ends machine id's migration that the VMM never sent: the
// guest runs on, untouched.
func (s *Server) endUnsent(id, message string) {
	phase := phaseFailed
	if s.cancelRequested(id) {
		phase, message = phaseCancelled, msgCancelled
	}
	s.finishSend(id, phase, message)
}

// finishSend records a terminal phase of machine id's running migration.
func (s *Server) finishSend(id, phase, message string) {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if err != nil || rec.Migration == nil || rec.Migration.Phase != phaseRunning {
		return
	}
	rec.Migration.Phase, rec.Migration.Message = phase, message
	if err := s.store.Save(rec); err != nil {
		s.log.Error("saving a migration's outcome", "id", id, "error", err)
	}
}

// CancelMigration asks the VMM to stop a running migration (best effort:
// past the switchover it completes). The relay is never cut: the VMM
// decides, and the outcome is read from it.
func (s *Server) CancelMigration(ctx context.Context, req *machinev1alpha1.CancelMigrationRequest) (*machinev1alpha1.CancelMigrationResponse, error) {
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
	m := rec.Migration
	if m == nil {
		return &machinev1alpha1.CancelMigrationResponse{Migration: &machinev1alpha1.MigrationStatus{}}, nil
	}
	if m.Phase == phaseRunning && !m.CancelRequested {
		m.CancelRequested = true
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
		if err := s.client(rec.Ref.ID).CancelMigration(ctx); err != nil {
			s.log.Info("cancel-migration", "id", rec.Ref.ID, "error", err)
		}
	}
	return &machinev1alpha1.CancelMigrationResponse{Migration: migrationStatus(m)}, nil
}
