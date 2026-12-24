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

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/configdisk"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/tapdev"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// link points name in dir at target, replacing what was there.
func link(dir, name, target string) error {
	path := filepath.Join(dir, name)
	if cur, err := os.Readlink(path); err == nil && cur == target {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(target, path)
}

// prepareVolume gives machine id's volume its file in the machine's
// directory: a link to its socket or block device, or to its empty disk in
// the scratch directory (prepareEmptyDisk).
func (s *Server) prepareVolume(id string, v *machinev1alpha1.Volume) error {
	dir := s.store.Dir(id)
	d := v.GetDevice()
	switch {
	case d.GetVhostUserBlkSocket() != "":
		return link(dir, volumeFile(v), d.GetVhostUserBlkSocket())
	case d.GetBlockPath() != "":
		return link(dir, volumeFile(v), d.GetBlockPath())
	default:
		return s.prepareEmptyDisk(id, v)
	}
}

// scratchDir is machine id's directory of empty disks.
func (s *Server) scratchDir(id string) string { return filepath.Join(s.cfg.ScratchDir, id) }

// prepareEmptyDisk makes machine id's empty disk v: a file in its scratch
// directory with all its blocks allocated (fallocate), so a guest never
// finds the host's disk full halfway through, and a link to it in the
// machine's directory. It is allocated under a temporary name and renamed
// into place, so a crash leaves no short disk behind. A disk of another
// size is CONFLICT before it gets here. A disk that does not fit, or
// would reach into the reserve (allocateScratch), is
// INSUFFICIENT_CAPACITY, and a scratch filesystem without fallocate
// FAILED_PRECONDITION; both leave nothing behind, not even an empty
// scratch directory of the machine.
//
// An earlier version kept the disk as a sparse file in the machine's
// directory: such a disk is kept where it is.
func (s *Server) prepareEmptyDisk(id string, v *machinev1alpha1.Volume) error {
	dir, name, size := s.store.Dir(id), volumeFile(v), v.GetDevice().GetEmptyDisk().GetSizeBytes()
	if fi, err := os.Lstat(filepath.Join(dir, name)); err == nil && fi.Mode().IsRegular() {
		return nil
	}
	sdir := s.scratchDir(id)
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(sdir, name)
	if fi, err := os.Stat(path); err != nil || fi.Size() != size {
		if err := s.allocateScratch(path, size); err != nil {
			_ = os.Remove(sdir) // only when empty
			return err
		}
	}
	return link(dir, name, path)
}

// scratchFits is INSUFFICIENT_CAPACITY when the scratch filesystem has
// less room than spec's EmptyDisks take together (scratchRoom: less the
// reserve when it is the state directory's). CreateMachine asks it of a
// new machine before it acquires or writes anything, so the computelet,
// finding no machine, rejects the copy to another host. It reads the
// room now: Creates of two machines may both pass it, and the later
// allocation of one then fail (prepareEmptyDisk: INSUFFICIENT_CAPACITY
// for a machine that exists, which the computelet reports and retries).
func (s *Server) scratchFits(spec *machinev1alpha1.MachineSpec) error {
	var need int64
	for _, v := range spec.GetVolumes() {
		need += v.GetDevice().GetEmptyDisk().GetSizeBytes()
	}
	if need == 0 {
		return nil
	}
	free, reserve, err := s.scratchRoom()
	if err != nil {
		return err
	}
	if need > free-reserve {
		return eristatus.InsufficientCapacity("the machine's empty disks, %d bytes, do not fit in the scratch directory %s, which has %d bytes free%s", need, s.cfg.ScratchDir, free, reserved(reserve))
	}
	return nil
}

// scratchRoom is the scratch filesystem's free bytes, and the reserve
// that EmptyDisks leave free of them: none unless the filesystem is the
// state directory's (scratchShared, scratchReserve).
func (s *Server) scratchRoom() (free, reserve int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(s.cfg.ScratchDir, &st); err != nil {
		return 0, 0, unavailable("the scratch directory %s: %v", s.cfg.ScratchDir, err)
	}
	free = int64(st.Bavail) * st.Bsize
	if s.scratchShared {
		reserve = scratchReserve(s.cfg.ScratchReserve, &st)
	}
	return free, reserve, nil
}

// scratchReserve is the reserve configured, of the filesystem st: none
// when negative, and when 0 the larger of DefaultScratchReserve and 1 %
// of the filesystem.
func scratchReserve(configured int64, st *unix.Statfs_t) int64 {
	switch {
	case configured < 0:
		return 0
	case configured > 0:
		return configured
	}
	return max(int64(DefaultScratchReserve), int64(st.Blocks)*st.Bsize/100)
}

// reserved says, for an error message, how much of the free space is
// reserved.
func reserved(reserve int64) string {
	if reserve == 0 {
		return ""
	}
	return fmt.Sprintf(", %d of them reserved for the state directory on the same filesystem", reserve)
}

// sameFilesystem reports whether a and b are on one filesystem: the same
// device id.
func sameFilesystem(a, b string) (bool, error) {
	var sa, sb unix.Stat_t
	if err := unix.Stat(a, &sa); err != nil {
		return false, fmt.Errorf("%s: %w", a, err)
	}
	if err := unix.Stat(b, &sb); err != nil {
		return false, fmt.Errorf("%s: %w", b, err)
	}
	return sa.Dev == sb.Dev, nil
}

// allocateScratch allocates the empty disk path of size bytes in the
// scratch directory, short of the reserve (scratchRoom), which a
// filesystem of its own does not keep: there the filesystem's ENOSPC
// decides.
func (s *Server) allocateScratch(path string, size int64) error {
	if s.scratchShared {
		free, reserve, err := s.scratchRoom()
		if err != nil {
			return err
		}
		if size > free-reserve {
			return eristatus.InsufficientCapacity("an empty disk of %d bytes does not fit in the scratch directory %s, which has %d bytes free%s", size, s.cfg.ScratchDir, free, reserved(reserve))
		}
	}
	return allocate(path, size)
}

// allocate makes path a file of size bytes, all of them allocated.
func allocate(path string, size int64) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = unix.Fallocate(int(f.Fd()), 0, 0, size)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		switch {
		case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT), errors.Is(err, unix.EFBIG):
			return eristatus.InsufficientCapacity("an empty disk of %d bytes does not fit in the scratch directory %s: %v", size, filepath.Dir(filepath.Dir(path)), err)
		case errors.Is(err, unix.EOPNOTSUPP):
			return status.Errorf(codes.FailedPrecondition, "the scratch directory %s is on a filesystem without fallocate: %v", filepath.Dir(filepath.Dir(path)), err)
		}
		return err
	}
	return os.Rename(tmp, path)
}

// prepareDir makes the machine's directory: its firmware link, its config
// disk (once: the build is deterministic) and its devices' files.
func (s *Server) prepareDir(ctx context.Context, rec *vmstate.Record, spec *machinev1alpha1.MachineSpec) error {
	dir := s.store.Dir(rec.Ref.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := link(dir, firmwareFile, s.cfg.Firmware); err != nil {
		return fmt.Errorf("the firmware: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, configImage)); errors.Is(err, os.ErrNotExist) {
		meta := configdisk.Meta{InstanceID: rec.Ref.MachineID, Hostname: rec.Ref.MachineID}
		if err := s.cfg.ConfigDisk.Build(ctx, filepath.Join(dir, configImage), spec.GetIgnition(), meta); err != nil {
			return err
		}
	}
	for _, v := range spec.GetVolumes() {
		if err := s.prepareVolume(rec.Ref.ID, v); err != nil {
			return fmt.Errorf("volume %s: %w", v.GetName(), err)
		}
	}
	for _, i := range spec.GetInterfaces() {
		if vu := i.GetDevice().GetVhostUser(); vu != nil {
			if err := link(dir, interfaceFile(i), vu.GetSocketPath()); err != nil {
				return fmt.Errorf("interface %s: %w", i.GetName(), err)
			}
		}
	}
	return nil
}

// startUnit starts machine id's VMM and waits until its API answers. A
// leftover unit (exited, or one whose VMM a crash left behind) is
// replaced.
func (s *Server) startUnit(ctx context.Context, id string, spec *machinev1alpha1.MachineSpec) error {
	// A new VMM, a new monitor clock (uptime.go).
	s.forgetClock(id)
	start := func() error {
		return s.cfg.Launcher.Start(ctx, id, launcher.Spec{
			Argv:   argv(s.cfg.CloudHypervisor),
			Dir:    s.store.Dir(id),
			Limits: limits(spec, s.cfg.MemoryOverhead),
			Stamp:  s.cfg.StateDir, Sandbox: s.vmmSandbox(),
		})
	}
	err := start()
	if errors.Is(err, launcher.ErrExists) {
		if err := s.replaceable(ctx, id); err != nil {
			return err
		}
		if err := s.cfg.Launcher.Kill(ctx, id); err != nil {
			return err
		}
		err = start()
	}
	if err != nil {
		return err
	}
	return s.waitPing(ctx, id)
}

// waitPing waits up to 10 s for machine id's VMM to answer. A VMM that
// answered had started its event monitor: the time bounds its clock
// (uptime.go).
func (s *Server) waitPing(ctx context.Context, id string) error {
	c := s.client(id)
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := c.Ping(ctx)
		if err == nil {
			s.boundClock(id, time.Now())
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the VMM does not answer: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// addNet adds an interface's device: a tap by its descriptors, or a
// vhost-user socket. chapi.ErrDuplicateID when the VMM has that id.
func (s *Server) addNet(ctx context.Context, c *chapi.Client, i *machinev1alpha1.Interface) error {
	n, q := netConfig(i)
	var fds []int
	if q > 0 {
		files, err := tapdev.Open(i.GetDevice().GetTap().GetName(), q)
		if err != nil {
			return err
		}
		defer tapdev.Close(files)
		fds = tapdev.Fds(files)
	}
	return c.AddNet(ctx, n, fds)
}

// realize brings an ACTIVE machine's VM up, step by step, each step
// skipped when done, so a Create after a crash resumes: the directory, the
// unit, vm.create, the nets, the record's Created, and vm.boot for
// POWER_ON. A created machine whose unit exited stays down: the provider
// never restarts a VM.
func (s *Server) realize(ctx context.Context, rec *vmstate.Record) error {
	id := rec.Ref.ID
	spec, err := rec.MachineSpec()
	if err != nil {
		return unavailable("%v", err)
	}
	if err := s.prepareDir(ctx, rec, spec); err != nil {
		return statusOr(err, "preparing machine %s: %v", id, err)
	}
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return unavailable("%v", err)
	}
	switch {
	case st.State == launcher.Running:
		if err := s.waitPing(ctx, id); err != nil {
			return unavailable("machine %s: %v", id, err)
		}
	case rec.Created:
		return nil
	default:
		if err := s.startUnit(ctx, id, spec); err != nil {
			return unavailable("starting machine %s: %v", id, err)
		}
	}
	c := s.client(id)
	info, err := c.Info(ctx)
	if errors.Is(err, chapi.ErrNotCreated) {
		if err := c.Create(ctx, vmConfig(spec)); err != nil {
			return unavailable("creating machine %s: %v", id, err)
		}
		info, err = c.Info(ctx)
	}
	if err != nil {
		return unavailable("machine %s: %v", id, err)
	}
	have := map[string]bool{}
	for _, n := range info.Config.Net {
		have[n.ID] = true
	}
	for _, i := range spec.GetInterfaces() {
		if have[interfaceID(i.GetName())] {
			continue
		}
		if err := s.addNet(ctx, c, i); err != nil && !errors.Is(err, chapi.ErrDuplicateID) {
			return unavailable("machine %s: interface %s: %v", id, i.GetName(), err)
		}
	}
	if !rec.Created {
		rec.Created = true
		if err := s.store.Save(rec); err != nil {
			return unavailable("saving machine %s: %v", id, err)
		}
	}
	if spec.GetPower() == machinev1alpha1.Power_POWER_ON && info.State == chapi.StateCreated {
		return s.boot(ctx, c, rec)
	}
	return nil
}

// boot is vm.boot, recorded in rec.Booted. The VMM opens the disks now: how
// is recorded before (noteDisks).
func (s *Server) boot(ctx context.Context, c *chapi.Client, rec *vmstate.Record) error {
	spec, err := rec.MachineSpec()
	if err != nil {
		return unavailable("%v", err)
	}
	info, err := c.Info(ctx)
	if err == nil {
		err = s.noteDisks(ctx, c, rec, spec, info)
	}
	if err != nil {
		return unavailable("booting machine %s: %v", rec.Ref.ID, err)
	}
	if err := s.store.Save(rec); err != nil {
		return unavailable("saving machine %s: %v", rec.Ref.ID, err)
	}
	if err := c.Boot(ctx); err != nil {
		return unavailable("booting machine %s: %v", rec.Ref.ID, err)
	}
	if !rec.Booted {
		rec.Booted = true
		if err := s.store.Save(rec); err != nil {
			return unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	return nil
}

// observe is the machine as its host sees it: the record, the unit and
// the VMM. A migration target that is receiving is never asked: its VMM
// answers no call until the migration ends.
func (s *Server) observe(ctx context.Context, rec *vmstate.Record) *machinev1alpha1.Machine {
	spec, _ := rec.MachineSpec()
	m := &machinev1alpha1.Machine{
		Ref:        &machinev1alpha1.MachineRef{Id: rec.Ref.ID, MachineId: rec.Ref.MachineID, Epoch: rec.Ref.Epoch},
		Mode:       wireMode(rec.Mode),
		Interfaces: spec.GetInterfaces(),
		Volumes:    spec.GetVolumes(),
		Migration:  migrationStatus(rec.Migration),
		// A target's disks are the guest's from its promotion on.
		DurableWrites: rec.Mode == subject.Active && durableWrites(rec, spec),
	}
	if r := rec.Receive; r != nil && r.State == vmstate.Promoted {
		m.Receive = &machinev1alpha1.MigrationReceive{State: machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PROMOTED, AttemptId: r.AttemptID}
	}
	switch {
	case rec.Migration != nil && rec.Migration.Phase == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED.String():
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
		return m
	case rec.Mode == subject.MigrationTarget:
		s.observeTarget(ctx, rec, m)
		return m
	case !rec.Created:
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_PENDING
		return m
	}
	st, err := s.cfg.Launcher.Status(ctx, rec.Ref.ID)
	if err != nil {
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_PENDING
		return m
	}
	if st.State != launcher.Running {
		s.noteExit(rec.Ref.ID, st)
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
		m.ExecutionState = machinev1alpha1.ExecutionState_EXECUTION_STATE_LOST
		return m
	}
	if st.Frozen {
		// A source VMM frozen past Complete answers nothing: its guest is
		// stopped where it was, paused.
		m.State, m.Power = machinev1alpha1.MachineState_MACHINE_STATE_RUNNING, machinev1alpha1.Power_POWER_ON
		return m
	}
	if rec.Standstill != nil {
		// Its state exists and does not execute. The VMM, which answers
		// nothing while it tries to pause, is not asked.
		m.State, m.Power = machinev1alpha1.MachineState_MACHINE_STATE_PAUSED, machinev1alpha1.Power_POWER_ON
		return m
	}
	info, err := s.client(rec.Ref.ID).Info(ctx)
	if err != nil {
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_PENDING
		return m
	}
	switch info.State {
	case chapi.StateRunning, chapi.StatePaused:
		m.State, m.Power = machinev1alpha1.MachineState_MACHINE_STATE_RUNNING, machinev1alpha1.Power_POWER_ON
	default:
		m.State, m.Power = machinev1alpha1.MachineState_MACHINE_STATE_STOPPED, machinev1alpha1.Power_POWER_OFF
	}
	// The devices are the record's: a hot-removed one stays in it until
	// the guest ejected it and the detach finished.
	return m
}

// migrationStatus is a record's latest migration attempt as the wire's: a
// running one whose cancel was requested is CANCEL_REQUESTED, and only a
// SUCCEEDED one handed the machine over (transfer_started): every FAILED
// one ended before Complete reached the target (see sendOutcome).
func migrationStatus(m *vmstate.Migration) *machinev1alpha1.MigrationStatus {
	if m == nil {
		return nil
	}
	phase := machinev1alpha1.MigrationPhase(machinev1alpha1.MigrationPhase_value[m.Phase])
	if m.Phase == phaseRunning && m.CancelRequested {
		phase = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCEL_REQUESTED
	}
	return &machinev1alpha1.MigrationStatus{
		Phase:           phase,
		TargetEndpoint:  m.TargetEndpoint,
		Message:         m.Message,
		AttemptId:       m.AttemptID,
		TransferStarted: m.Phase == phaseSucceeded,
	}
}

// powerOff stops machine id's guest: the ACPI power button, then, at
// deadline, vm.shutdown. The VMM stays.
func (s *Server) powerOff(ctx context.Context, id string, deadline time.Time) {
	c := s.client(id)
	running := func() bool {
		info, err := c.Info(ctx)
		return err == nil && info.State == chapi.StateRunning
	}
	if !running() {
		return
	}
	if err := c.PowerButton(ctx); err != nil {
		s.log.Warn("power button", "id", id, "error", err)
	}
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
		if !running() {
			return
		}
	}
	if err := c.Shutdown(ctx); err != nil && running() {
		s.log.Error("stopping the VM", "id", id, "error", err)
	}
}

// noteExit logs, once per machine, how its VMM ended.
func (s *Server) noteExit(id string, st launcher.Status) {
	if st.State != launcher.Exited {
		return
	}
	s.exitedMu.Lock()
	defer s.exitedMu.Unlock()
	if s.exited[id] {
		return
	}
	s.exited[id] = true
	s.log.Warn("the VM's VMM ended", "id", id, "exit_code", st.ExitCode, "signal", st.Signal)
}

// replaceable refuses to replace unit id when another state directory
// started it (another daemon's); an unstamped one, an earlier version's,
// is this host's.
func (s *Server) replaceable(ctx context.Context, id string) error {
	st, err := s.cfg.Launcher.Status(ctx, id)
	if err != nil {
		return err
	}
	if st.Stamp != "" && st.Stamp != s.cfg.StateDir {
		return fmt.Errorf("unit %s was started for the state directory %s, not %s: never replaced", id, st.Stamp, s.cfg.StateDir)
	}
	return nil
}
