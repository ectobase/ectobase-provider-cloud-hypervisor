// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"time"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// A power off is graceful first and hard then: the ACPI power button, and at
// the graceful timeout vm.shutdown, and where the VMM does not finish that,
// because the storage answers nothing, SIGKILL. The hard stop is recorded
// before it begins, and from then on nothing boots or resumes the guest until
// its VM is gone, also over a restart of this runtime.
//
// The VM is gone once its VMM says so, or once the VMM's unit has no task left:
// a thread that is in the kernel outlives the SIGKILL, and may still write
// (launcher.Status.Ending). A request that outlives even that is the volume
// plugin's to wait for, before it lets go of the device, and this runtime's
// before it gives the device to a guest again (staleRequests).

// shutdownTimeout bounds the vm.shutdown of a hard stop. It covers a vm.pause
// still running (standstill.go). With the storage dead the VMM never answers:
// it waits for the requests before it closes the disks.
var shutdownTimeout = 45 * time.Second

// stopBackoff is the wait after a hard stop that did not end the VM; it
// doubles up to stopBackoffMax.
var stopBackoff, stopBackoffMax = time.Second, 10 * time.Second

// powerOff stops machine id's guest. The VMM stays, unless it had to be
// killed. It goes on, without a limit, until the VM is gone or the power off is
// taken back (its context ends).
func (s *Server) powerOff(ctx context.Context, id string) {
	if !s.stopDue(id) {
		if info, err := s.client(id).Info(ctx); err == nil && info.State == chapi.StateRunning {
			if err := s.client(id).PowerButton(ctx); err != nil {
				s.log.Warn("power button", "id", id, "error", err)
			}
		}
	}
	// A VMM that does not answer is waited for too: with its disks dead it
	// hangs in the guest's own power off.
	for !s.stopDue(id) && !s.vmGone(ctx, id) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
	for backoff := stopBackoff; !s.stopHard(ctx, id); backoff = min(2*backoff, stopBackoffMax) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

// stopHard is one try at the hard stop of machine id. It reports whether the
// VM is gone, and the record says so.
func (s *Server) stopHard(ctx context.Context, id string) bool {
	return (s.vmGone(ctx, id) || s.beginHardStop(ctx, id) && s.endVM(ctx, id)) && s.endHardStop(id)
}

// stopDue reports whether machine id's hard stop is due.
func (s *Server) stopDue(id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	return err == nil && hardStopDue(rec)
}

// hardStopDue: rec is being stopped hard, or the graceful timeout of its
// POWER_OFF is over.
func hardStopDue(rec *vmstate.Record) bool {
	return rec.HardStop || wantsOff(rec) && !time.Now().Before(rec.StopDeadline)
}

func wantsOff(rec *vmstate.Record) bool {
	spec, err := rec.MachineSpec()
	return err == nil && spec.GetPower() == machinev1alpha1.Power_POWER_OFF
}

// beginHardStop records that machine id's hard stop begins, when it is due,
// and reports whether it may. Once recorded, a restart does not take it back,
// and a POWER_ON is refused: the VMM may have the vm.shutdown already. It waits
// for the end of a live migration: until then nobody knows whose the guest is.
func (s *Server) beginHardStop(ctx context.Context, id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if err != nil || ctx.Err() != nil || !hardStopDue(rec) || rec.Migration != nil && rec.Migration.Phase == phaseRunning {
		return false
	}
	if rec.HardStop {
		return true
	}
	rec.HardStop = true
	if err := s.store.Save(rec); err != nil {
		s.log.Error("saving the hard stop of a machine", "id", id, "error", err)
		return false
	}
	return true
}

// endHardStop records that machine id's VM is gone: a POWER_ON may boot it
// again, if its VMM is still there. It reports whether that is saved.
func (s *Server) endHardStop(id string) bool {
	unlock := s.lock(id)
	defer unlock()
	rec, err := s.store.Load(id)
	if errors.Is(err, vmstate.ErrNoRecord) {
		return true
	}
	if err != nil {
		return false
	}
	if !rec.HardStop {
		return true
	}
	rec.HardStop = false
	if err := s.store.Save(rec); err != nil {
		s.log.Error("saving the end of a machine's hard stop", "id", id, "error", err)
		return false
	}
	return true
}

// refuseHardStop refuses what a machine whose hard stop began cannot take:
// FAILED_PRECONDITION, transient.
func refuseHardStop(rec *vmstate.Record, what string) error {
	if !rec.HardStop {
		return nil
	}
	return failedPrecondition("machine %s: %s waits: its VM is being stopped hard, which nothing takes back; retry", rec.Ref.ID, what)
}

// endVM ends machine id's VM, whose hard stop is recorded: vm.shutdown, and
// where the VMM does not finish it in time its kill. It reports whether the VM
// is gone.
func (s *Server) endVM(ctx context.Context, id string) bool {
	if s.vmGone(ctx, id) {
		return true
	}
	if st, err := s.cfg.Launcher.Status(ctx, id); err != nil {
		return false
	} else if !st.Ending {
		c := s.client(id)
		c.Timeout = shutdownTimeout
		err := c.Shutdown(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if s.vmGone(ctx, id) {
			return true
		}
		s.log.Warn("killing the VMM of a machine to be powered off: it does not finish the shutdown, as when its disks do not answer", "id", id, "error", err)
	}
	if err := s.cfg.Launcher.Kill(ctx, id); err != nil {
		s.log.Warn("killing the VMM", "id", id, "error", err)
	}
	return s.vmGone(ctx, id)
}

// vmGone reports whether it is certain that machine id has no VM any more: its
// VMM says so, or has ended.
func (s *Server) vmGone(ctx context.Context, id string) bool {
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return false
	}
	if st.State != launcher.Running {
		return true
	}
	if st.Ending || st.Frozen {
		return false // it answers nothing
	}
	info, err := s.client(id).Info(ctx)
	return errors.Is(err, chapi.ErrNotCreated) || err == nil && (info.State == chapi.StateCreated || info.State == chapi.StateShutdown)
}
