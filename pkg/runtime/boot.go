// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// A vm.boot may outlive its call, and this process: the VMM opens the disks in
// it, and with the storage dead it answers nothing until the storage is back.
// Then the guest runs, though nobody waits for it any more, or the vm.boot
// fails. One that fails late, as at the lock of a disk, leaves a VM that is
// "Created", that never ran, and that no vm.boot starts any more ("VM is
// already created"): vm.shutdown clears it.
//
// So a vm.boot is recorded before it is sent (Record.Booting), and its outcome
// is read from what is on disk, the record and the VMM's events:
//
//   - "booted": the guest ran. That is recorded before anything is answered for
//     the machine (load): a guest that powered itself off since is not started
//     again by a repeated CreateMachine.
//   - all of the events, and no "booted": the guest never executed an
//     instruction, as cloud-hypervisor starts the vCPUs last, and says "booted"
//     when they run. What is left of that VM is cleared, and it is booted again.
//     (It ignores a failed write of an event: on a full disk a "booted" can be
//     missing here though the guest ran.)
//   - anything else proves nothing: the VMM is killed, and the machine is
//     TERMINATED.

// load loads machine id's record. A guest that began to run after its vm.boot
// was given up is recorded first.
func (s *Server) load(id string) (*vmstate.Record, error) {
	rec, err := s.store.Load(id)
	if err != nil {
		return rec, err
	}
	if rec.Booting == nil {
		s.restoreDriverPosition(rec)
		return rec, nil
	}
	if booted, _ := s.bootOutcome(rec); booted {
		if err := s.noteBooted(rec); err != nil {
			return nil, err
		}
	}
	return rec, nil
}

func (s *Server) noteBooted(rec *vmstate.Record) error {
	rec.DriverBoots++
	if rec.Booting != nil && rec.Booting.EventsFrom >= 0 {
		s.beginDriverHistory(rec)
	}
	rec.Booted, rec.Booting = true, nil
	return s.store.Save(rec)
}

// bootOutcome is what the VMM's events say of the vm.boot in progress: its guest
// ran, or it is certain that it never did. Neither: not known. The VMM must have
// answered since, so that it is over.
func (s *Server) bootOutcome(rec *vmstate.Record) (booted, never bool) {
	events, err := chapi.ReadAllEvents(filepath.Join(s.store.Dir(rec.Ref.ID), eventsFile))
	from := rec.Booting.EventsFrom
	since := from >= 0 && len(events) >= from // events[from:] are since the call
	if !since {
		from = 0
	}
	// One that may be from an earlier vm.boot proves nothing.
	if chapi.LastOf(events, from, "booted") != "" && (since || !rec.Booted) {
		return true, false
	}
	return false, since && err == nil
}

// boot is vm.boot of a VM that is Created. The VMM opens the disks now: how is
// recorded before (noteDisks).
func (s *Server) boot(ctx context.Context, c *chapi.Client, rec *vmstate.Record) error {
	spec, err := rec.MachineSpec()
	if err != nil {
		return unavailable("%v", err)
	}
	if rec.Booting != nil {
		if again, err := s.settleBoot(ctx, c, rec); err != nil || !again {
			return err
		}
	}
	info, err := c.Info(ctx)
	if err == nil {
		err = s.noteDisks(ctx, c, rec, spec, info)
	}
	if err != nil {
		return unavailable("booting machine %s: %v", rec.Ref.ID, err)
	}
	// The requests of an earlier VMM: this one has opened no disk.
	if err := staleRequests(spec.GetVolumes()...); err != nil {
		rec.BootWaits = true
		if serr := s.store.Save(rec); serr != nil {
			return unavailable("saving machine %s: %v", rec.Ref.ID, serr)
		}
		return unavailable("machine %s is not booted yet: %v", rec.Ref.ID, err)
	}
	// The devices carried into this boot are its boot devices, even
	// when the monitor has not written the new boot events yet.
	rec.DriverWatches, rec.DriverHistory = nil, chapi.EventPosition{}
	rec.BootWaits, rec.Booting = false, &vmstate.Booting{EventsFrom: -1}
	if events, err := chapi.ReadAllEvents(filepath.Join(s.store.Dir(rec.Ref.ID), eventsFile)); err == nil {
		rec.Booting.EventsFrom = len(events)
		// The guest may also reboot on its own. Count every earlier boot
		// already visible, and remember successful calls still in the queue.
		seen := 0
		for _, e := range events {
			if chapi.IsBoot(e.Source, e.Event) {
				seen++
			}
		}
		rec.DriverBoots = max(rec.DriverBoots, seen)
	}
	if err := s.store.Save(rec); err != nil {
		return unavailable("saving machine %s: %v", rec.Ref.ID, err)
	}
	if err := c.Boot(ctx); err != nil {
		return unavailable("booting machine %s: %v", rec.Ref.ID, err)
	}
	if err := s.noteBooted(rec); err != nil {
		return unavailable("saving machine %s: %v", rec.Ref.ID, err)
	}
	return nil
}

// settleBoot ends the vm.boot in progress of a machine whose VMM says that its
// VM is Created, and reports whether to boot it (again).
func (s *Server) settleBoot(ctx context.Context, c *chapi.Client, rec *vmstate.Record) (again bool, err error) {
	id := rec.Ref.ID
	switch booted, never := s.bootOutcome(rec); {
	case booted: // and it is off again
		if err := s.noteBooted(rec); err != nil {
			return false, unavailable("saving machine %s: %v", id, err)
		}
		return false, nil
	case !never:
		s.log.Warn("killing the VMM of a machine whose vm.boot failed: its events do not prove that the guest never ran", "id", id)
		if err := s.cfg.Launcher.Kill(ctx, id); err != nil {
			return false, unavailable("killing machine %s: %v", id, err)
		}
		return false, nil
	}
	// The VMM refuses it when the vm.boot failed before there was a VM.
	var refused *chapi.APIError
	if err := c.Shutdown(ctx); err != nil && !errors.As(err, &refused) {
		return false, unavailable("machine %s: clearing a VM that did not boot: %v", id, err)
	}
	rec.Booting = nil
	return true, nil
}
