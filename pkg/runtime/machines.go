// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// CreateMachine acquires the machine and, for an ACTIVE one, brings its
// VM up; a MIGRATION_TARGET waits for PrepareMigration. The identity is
// ref, mode, resources and ignition: a repeated Create returns the current
// machine, and resumes a Create that a crash interrupted. Its power,
// interfaces and volumes are not compared and their devices not checked
// (ERI spec §7.6). A new machine whose EmptyDisks do not fit the scratch
// directory is INSUFFICIENT_CAPACITY, before anything is acquired or
// written (scratchFits), so the computelet, finding no machine, rejects the
// copy. A machine the host has answers it too when its disk does not fit
// (a Create that a crash interrupted, two Creates that both passed
// scratchFits): GetMachine finds that machine, and the computelet reports
// Ready=False/InsufficientCapacity and retries rather than rejecting.
func (s *Server) CreateMachine(ctx context.Context, req *machinev1alpha1.CreateMachineRequest) (*machinev1alpha1.CreateMachineResponse, error) {
	ref := req.GetRef()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	mode, err := grantMode(req.GetMode())
	if err != nil {
		return nil, err
	}
	spec := req.GetSpec()
	if err := validateIdentity(spec); err != nil {
		return nil, err
	}
	_ = staleRequests(spec.GetVolumes()...) // before the lock: readSetting
	unlock := s.lock(ref.GetId())
	defer unlock()

	rec, err := s.load(ref.GetId())
	if err != nil && !errors.Is(err, vmstate.ErrNoRecord) {
		return nil, unavailable("reading machine %s: %v", ref.GetId(), err)
	}
	if rec != nil && rec.Ref.MachineID != ref.GetMachineId() {
		return nil, eristatus.Conflict("machine %s already exists for machine_id %s", ref.GetId(), rec.Ref.MachineID)
	}
	if rec == nil {
		if s.deletedElsewhere(ref) {
			return nil, eristatus.Conflict("machine %s was deleted and can't be created again", ref.GetId())
		}
		// Only a new machine's devices are checked; a repeated Create's are
		// ignored (validateIdentity).
		if err := validateDevices(spec); err != nil {
			return nil, err
		}
		// Before anything is acquired or written: GetMachine then finds
		// no machine, and the computelet rejects the copy.
		if err := s.scratchFits(spec); err != nil {
			return nil, err
		}
	}
	if err := s.withSubject(ref.GetMachineId(), func(t *subject.Tracker) error {
		return t.Acquire(ref.GetMachineId(), ref.GetId(), ref.GetEpoch(), mode)
	}); err != nil {
		return nil, err
	}
	if rec != nil {
		stored, err := rec.MachineSpec()
		if err != nil {
			return nil, unavailable("%v", err)
		}
		if !proto.Equal(stored.GetResources(), spec.GetResources()) || !bytes.Equal(stored.GetIgnition(), spec.GetIgnition()) {
			return nil, eristatus.Conflict("machine %s already exists with different resources or ignition", ref.GetId())
		}
		// A crash may have come before vm.boot: realize resumes until the
		// machine booted once.
		if rec.Mode == subject.Active && (!rec.Created || !rec.Booted) {
			if err := s.realize(ctx, rec); err != nil {
				return nil, err
			}
		}
		return &machinev1alpha1.CreateMachineResponse{Machine: s.observe(ctx, rec)}, nil
	}

	rec = &vmstate.Record{Ref: vmstate.Ref{ID: ref.GetId(), MachineID: ref.GetMachineId(), Epoch: ref.GetEpoch()}, Mode: mode}
	if vols := spec.GetVolumes(); len(vols) > 0 {
		rec.Boot = vols[0].GetName()
	}
	if err := rec.SetMachineSpec(spec); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "spec: %v", err)
	}
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", ref.GetId(), err)
	}
	if mode == subject.Active {
		if err := s.realize(ctx, rec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.CreateMachineResponse{Machine: s.observe(ctx, rec)}, nil
}

// DeleteMachine ends a machine for good: it tombstones the holder, then kills
// the machine's VM and its relay unit and removes its directory, also when its
// record does not load. The tombstone comes first, so a Delete that fails
// midway leaves nothing that acts under the holder, and a repeated Delete
// finishes. It stays, and bars the id, whatever machine_id a Create names
// (deletedElsewhere), also of a machine this host never had: a Create still
// under way finds it once it has the machine's lock. Like every cleanup verb
// it succeeds for unknown machines.
func (s *Server) DeleteMachine(ctx context.Context, req *machinev1alpha1.DeleteMachineRequest) (*machinev1alpha1.DeleteMachineResponse, error) {
	ref := req.GetRef()
	if !vmstate.ValidID(ref.GetId()) {
		// No machine can have that id: CreateMachine refuses it.
		return &machinev1alpha1.DeleteMachineResponse{}, nil
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.store.Load(ref.GetId())
	if err != nil && !errors.Is(err, vmstate.ErrNoRecord) {
		// A record that does not load is deleted all the same: its units
		// and directory go, and the holder named by ref is tombstoned.
		s.log.Error("deleting a machine whose record does not load", "id", ref.GetId(), "error", err)
		rec = nil
	}
	// Without a machine_id it is the subject "", which no Create can name.
	subj := ref.GetMachineId()
	if rec != nil {
		subj = rec.Ref.MachineID
	}
	if err := s.withSubject(subj, func(t *subject.Tracker) error { t.Tombstone(subj, ref.GetId()); return nil }); err != nil {
		return nil, err
	}
	s.stopAllBackground(ref.GetId())
	s.endSession(ref.GetId())
	s.exitedMu.Lock()
	delete(s.exited, ref.GetId())
	s.exitedMu.Unlock()
	s.forgetClock(ref.GetId())
	if rec != nil {
		s.withdrawReceive(rec)
	}
	// The VMM before its relay: a source relay that holds a paused VMM after
	// Complete must not let it resume.
	for _, unit := range []string{ref.GetId(), launcher.RelayID(ref.GetId())} {
		if err := s.cfg.Launcher.Kill(ctx, unit); err != nil {
			return nil, unavailable("killing machine %s: %v", ref.GetId(), err)
		}
	}
	// Its scratch first: a Delete that fails midway is repeated while the
	// directory, which lists the machine, is there.
	if err := vmstate.RemoveAll(s.scratchDir(ref.GetId())); err != nil {
		return nil, unavailable("removing machine %s's scratch: %v", ref.GetId(), err)
	}
	if err := s.store.Remove(ref.GetId()); err != nil {
		return nil, unavailable("removing machine %s: %v", ref.GetId(), err)
	}
	// The source epoch is retired: its attempts' tombstones went with the
	// record.
	s.forgetAttempts(ref.GetId())
	return &machinev1alpha1.DeleteMachineResponse{}, nil
}

// deletedElsewhere reports whether a DeleteMachine of ref's id left its
// tombstone under another machine_id than ref's, whose own Acquire judges.
// The id's lock is held.
func (s *Server) deletedElsewhere(ref *machinev1alpha1.MachineRef) bool {
	return slices.ContainsFunc(s.tracker.SubjectIDs(), func(subj string) bool {
		st, _ := s.tracker.Snapshot(subj)
		return subj != ref.GetMachineId() && slices.Contains(st.ReleasedIDs, ref.GetId())
	})
}

// GetMachine is a machine as observed.
func (s *Server) GetMachine(ctx context.Context, req *machinev1alpha1.GetMachineRequest) (*machinev1alpha1.GetMachineResponse, error) {
	if !vmstate.ValidID(req.GetId()) {
		return nil, status.Errorf(codes.NotFound, "machine %s not found", req.GetId())
	}
	unlock := s.lock(req.GetId())
	defer unlock()
	rec, err := s.load(req.GetId())
	if errors.Is(err, vmstate.ErrNoRecord) {
		return nil, status.Errorf(codes.NotFound, "machine %s not found", req.GetId())
	}
	if err != nil {
		return nil, unavailable("reading machine %s: %v", req.GetId(), err)
	}
	return &machinev1alpha1.GetMachineResponse{Machine: s.observe(ctx, rec)}, nil
}

// ListMachines is every machine as observed, by id.
func (s *Server) ListMachines(ctx context.Context, _ *machinev1alpha1.ListMachinesRequest) (*machinev1alpha1.ListMachinesResponse, error) {
	ids, err := s.store.IDs()
	if err != nil {
		return nil, unavailable("listing machines: %v", err)
	}
	resp := &machinev1alpha1.ListMachinesResponse{}
	for _, id := range ids {
		unlock := s.lock(id)
		rec, err := s.load(id)
		if err == nil {
			resp.Machines = append(resp.Machines, s.observe(ctx, rec))
		}
		unlock()
		if err != nil && !errors.Is(err, vmstate.ErrNoRecord) {
			return nil, unavailable("reading machine %s: %v", id, err)
		}
	}
	return resp, nil
}

// UpdatePower records the desired power and moves the VM towards it:
// vm.boot for POWER_ON; for POWER_OFF the ACPI power button, then the hard
// stop after the graceful timeout, in the background (poweroff.go); a repeated
// POWER_OFF joins the stop in progress and keeps its deadline. A POWER_ON
// takes it back until the hard stop began. The VMM stays, unless the hard stop
// had to kill it. A received migration target, either value, is
// PROMOTION_REQUIRED: only Promote resumes it.
func (s *Server) UpdatePower(ctx context.Context, req *machinev1alpha1.UpdatePowerRequest) (*machinev1alpha1.UpdatePowerResponse, error) {
	power := req.GetPower()
	if power != machinev1alpha1.Power_POWER_ON && power != machinev1alpha1.Power_POWER_OFF {
		return nil, status.Errorf(codes.InvalidArgument, "power %v is not allowed", power)
	}
	ref := req.GetRef()
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	if power == machinev1alpha1.Power_POWER_ON { // before the lock: readSetting
		if rec, err := s.store.Load(ref.GetId()); err == nil {
			spec, _ := rec.MachineSpec()
			_ = staleRequests(spec.GetVolumes()...)
		}
	}
	unlock := s.lock(ref.GetId())
	defer unlock()
	rec, err := s.use(ref)
	if err != nil {
		return nil, err
	}
	if err := s.refusePromotionRequired(rec); err != nil {
		return nil, err
	}
	spec, err := rec.MachineSpec()
	if err != nil {
		return nil, unavailable("%v", err)
	}
	id := ref.GetId()
	var st launcher.Status
	if rec.Created {
		if st, err = s.cfg.Launcher.Status(ctx, id); err != nil {
			return nil, unavailable("%v", err)
		}
	}
	if power == machinev1alpha1.Power_POWER_ON {
		if err := s.refuseOn(rec, st); err != nil {
			return nil, err
		}
		if err := refuseHardStop(rec, "a power on"); err != nil {
			return nil, err
		}
	}
	spec.Power = power
	// The first POWER_OFF sets the stop's deadline; a repeat keeps it.
	switch {
	case power == machinev1alpha1.Power_POWER_ON:
		rec.StopDeadline = time.Time{}
	case rec.StopDeadline.IsZero():
		rec.StopDeadline = time.Now().Add(s.cfg.GracefulStopTimeout)
	}
	if err := rec.SetMachineSpec(spec); err != nil {
		return nil, unavailable("%v", err)
	}
	if err := s.store.Save(rec); err != nil {
		return nil, unavailable("saving machine %s: %v", ref.GetId(), err)
	}
	if rec.Created {
		if st.State == launcher.Running && rec.Standstill != nil {
			// Its task sees the new power, and is the only one to act on the
			// VM until the standstill ends.
			s.startUnstick(id)
		} else if st.State == launcher.Running {
			switch power {
			case machinev1alpha1.Power_POWER_ON:
				s.stopBackground("stop/" + id)
				c := s.client(id)
				info, err := c.Info(ctx)
				if err != nil {
					return nil, unavailable("machine %s: %v", id, err)
				}
				if info.State == chapi.StateCreated {
					if err := s.boot(ctx, c, rec); err != nil {
						return nil, err
					}
				}
			case machinev1alpha1.Power_POWER_OFF:
				s.startBackground("stop/"+id, func(ctx context.Context) { s.powerOff(ctx, id) })
			}
		}
	}
	return &machinev1alpha1.UpdatePowerResponse{Machine: s.observe(ctx, rec)}, nil
}

// refuseOn refuses POWER_ON of a TERMINATED machine, whose unit st is:
// one that migrated away, or whose VMM ended (it crashed, was killed, or
// the host rebooted). The provider never starts a VM again: the machine
// keeps its record and stays TERMINATED until it is deleted. The answer is
// FAILED_PRECONDITION without an ERI reason; what core does with a
// TERMINATED machine is core's to decide.
func (s *Server) refuseOn(rec *vmstate.Record, st launcher.Status) error {
	id := rec.Ref.ID
	switch {
	case rec.Migration != nil && rec.Migration.Phase == phaseSucceeded:
		return failedPrecondition("machine %s is TERMINATED: it migrated away to %s, and cannot be powered on here", id, rec.Migration.TargetEndpoint)
	case rec.Created && st.State != launcher.Running:
		return failedPrecondition("machine %s is TERMINATED: its VMM ended (%s), and the provider never starts a VM again; delete it and create it anew", id, exitString(st))
	}
	return nil
}
