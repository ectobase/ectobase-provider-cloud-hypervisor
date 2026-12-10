// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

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

// prepareVolume gives a volume its file in dir: a link to its socket or
// block device, or a sparse empty disk created on first use.
func prepareVolume(dir string, v *machinev1alpha1.Volume) error {
	d := v.GetDevice()
	switch {
	case d.GetVhostUserBlkSocket() != "":
		return link(dir, volumeFile(v), d.GetVhostUserBlkSocket())
	case d.GetBlockPath() != "":
		return link(dir, volumeFile(v), d.GetBlockPath())
	default:
		path := filepath.Join(dir, volumeFile(v))
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		return f.Truncate(d.GetEmptyDisk().GetSizeBytes())
	}
}

// removeVolume removes a volume's file from dir.
func removeVolume(dir string, v *machinev1alpha1.Volume) { //nolint:unused // used from plan Task 12
	_ = os.Remove(filepath.Join(dir, volumeFile(v)))
}

// prepareDir makes the machine's directory: its config disk (once: the
// build is deterministic) and its devices' files.
func (s *Server) prepareDir(ctx context.Context, rec *vmstate.Record, spec *machinev1alpha1.MachineSpec) error {
	dir := s.store.Dir(rec.Ref.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, configImage)); errors.Is(err, os.ErrNotExist) {
		meta := configdisk.Meta{InstanceID: rec.Ref.MachineID, Hostname: rec.Ref.MachineID}
		if err := s.cfg.ConfigDisk.Build(ctx, filepath.Join(dir, configImage), spec.GetIgnition(), meta); err != nil {
			return err
		}
	}
	for _, v := range spec.GetVolumes() {
		if err := prepareVolume(dir, v); err != nil {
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
	start := func() error {
		return s.cfg.Launcher.Start(ctx, id, launcher.Spec{
			Argv:   argv(s.cfg.CloudHypervisor),
			Dir:    s.store.Dir(id),
			Limits: limits(spec, s.cfg.MemoryOverhead),
		})
	}
	err := start()
	if errors.Is(err, launcher.ErrExists) {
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

// waitPing waits up to 10 s for machine id's VMM to answer.
func (s *Server) waitPing(ctx context.Context, id string) error {
	c := s.client(id)
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := c.Ping(ctx)
		if err == nil {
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
		return unavailable("preparing machine %s: %v", id, err)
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
		if err := c.Create(ctx, vmConfig(s.cfg.Firmware, spec)); err != nil {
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
		if err := c.Boot(ctx); err != nil {
			return unavailable("booting machine %s: %v", id, err)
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
	}
	switch {
	case rec.Migration != nil && rec.Migration.Phase == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED.String():
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
		return m
	case rec.Mode == subject.MigrationTarget && !rec.Created:
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION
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
		m.State = machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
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
	// The devices the VMM has: a hot-removed one stays until the guest
	// ejects it.
	have := map[string]bool{}
	for _, d := range info.Config.Disks {
		have[d.ID] = true
	}
	for _, n := range info.Config.Net {
		have[n.ID] = true
	}
	m.Volumes = slices.DeleteFunc(slices.Clone(spec.GetVolumes()), func(v *machinev1alpha1.Volume) bool { return !have[volumeID(v.GetName())] })
	m.Interfaces = slices.DeleteFunc(slices.Clone(spec.GetInterfaces()), func(i *machinev1alpha1.Interface) bool { return !have[interfaceID(i.GetName())] })
	return m
}

// migrationStatus is a record's migration as the wire's.
func migrationStatus(m *vmstate.Migration) *machinev1alpha1.MigrationStatus {
	if m == nil {
		return nil
	}
	return &machinev1alpha1.MigrationStatus{
		Phase:          machinev1alpha1.MigrationPhase(machinev1alpha1.MigrationPhase_value[m.Phase]),
		TargetEndpoint: m.TargetEndpoint,
		Message:        m.Message,
	}
}

// powerOff stops machine id's guest: the ACPI power button, then, after
// the graceful timeout, vm.shutdown. The VMM stays.
func (s *Server) powerOff(ctx context.Context, id string) {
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
	deadline := time.Now().Add(s.cfg.GracefulStopTimeout)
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
