// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// plug loads ref's record for a hot-plug: an epoch-checked, ACTIVE
// machine. It also reports whether the VMM runs, so the device is plugged
// now (hot while the VM runs, cold while it is off); otherwise it is only
// recorded.
func (s *Server) plug(ctx context.Context, ref *machinev1alpha1.MachineRef) (*vmstate.Record, *machinev1alpha1.MachineSpec, bool, error) {
	rec, err := s.use(ref)
	if err != nil {
		return nil, nil, false, err
	}
	if rec.Mode != subject.Active {
		return nil, nil, false, eristatus.ModeConflict("machine %s is a migration target; hot-plug it once promoted", ref.GetId())
	}
	spec, err := rec.MachineSpec()
	if err != nil {
		return nil, nil, false, unavailable("%v", err)
	}
	if !rec.Created {
		return rec, spec, false, nil
	}
	st, err := s.cfg.Launcher.Status(ctx, ref.GetId())
	if err != nil {
		return nil, nil, false, unavailable("%v", err)
	}
	return rec, spec, st.State == launcher.Running, nil
}

// save writes spec into rec.
func (s *Server) save(rec *vmstate.Record, spec *machinev1alpha1.MachineSpec) error {
	if err := rec.SetMachineSpec(spec); err != nil {
		return unavailable("%v", err)
	}
	if err := s.store.Save(rec); err != nil {
		return unavailable("saving machine %s: %v", rec.Ref.ID, err)
	}
	return nil
}

// detach takes device devID out of the machine: out of a live VMM first,
// marked Detaching in the record meanwhile, and out of the record and the
// directory once the guest ejected it. done is false while the guest has
// not; the call is repeated until it is.
func (s *Server) detach(ctx context.Context, rec *vmstate.Record, spec *machinev1alpha1.MachineSpec, devID string, live bool) (done bool, err error) {
	if live {
		c := s.client(rec.Ref.ID)
		info, err := c.Info(ctx)
		if err != nil {
			return false, unavailable("machine %s: %v", rec.Ref.ID, err)
		}
		if info.Has(devID) {
			if !slices.Contains(rec.Detaching, devID) {
				rec.Detaching = append(rec.Detaching, devID)
				if err := s.save(rec, spec); err != nil {
					return false, err
				}
			}
			// Again on every call: a guest that missed the ACPI eject
			// request gets another.
			if err := c.RemoveDevice(ctx, devID); err != nil && !errors.Is(err, chapi.ErrNoDevice) {
				s.log.Debug("removing a device", "id", rec.Ref.ID, "device", devID, "error", err)
			}
			if info, err = c.Info(ctx); err != nil {
				return false, unavailable("machine %s: %v", rec.Ref.ID, err)
			}
			if info.Has(devID) {
				return false, nil
			}
		}
	}
	dir := s.store.Dir(rec.Ref.ID)
	var files []string
	spec.Volumes = slices.DeleteFunc(spec.Volumes, func(v *machinev1alpha1.Volume) bool {
		if volumeID(v.GetName()) != devID {
			return false
		}
		files = append(files, filepath.Join(dir, volumeFile(v)))
		if v.GetDevice().GetEmptyDisk() != nil {
			files = append(files, filepath.Join(s.scratchDir(rec.Ref.ID), volumeFile(v)))
		}
		return true
	})
	spec.Interfaces = slices.DeleteFunc(spec.Interfaces, func(i *machinev1alpha1.Interface) bool {
		if interfaceID(i.GetName()) != devID {
			return false
		}
		if i.GetDevice().GetVhostUser() != nil {
			files = append(files, filepath.Join(dir, interfaceFile(i)))
		}
		return true
	})
	rec.Detaching = slices.DeleteFunc(rec.Detaching, func(id string) bool { return id == devID })
	delete(rec.Disks, devID)
	if err := s.save(rec, spec); err != nil {
		return false, err
	}
	for _, f := range files {
		_ = os.Remove(f)
	}
	return true, nil
}

// settle finishes the detach of devID if one is in progress before an
// Attach: UNAVAILABLE while the guest has not ejected it.
func (s *Server) settle(ctx context.Context, rec *vmstate.Record, spec *machinev1alpha1.MachineSpec, devID, what string, live bool) error {
	if !slices.Contains(rec.Detaching, devID) {
		return nil
	}
	done, err := s.detach(ctx, rec, spec, devID, live)
	if err != nil {
		return err
	}
	if !done {
		return unavailable("%s is still being removed; retry", what)
	}
	return nil
}

// sameDisk reports whether the VMM's disk have is the one want configures.
func sameDisk(have, want chapi.DiskConfig) bool {
	return have.Path == want.Path && have.Readonly == want.Readonly && have.Direct == want.Direct &&
		have.VhostUser == want.VhostUser && have.VhostSocket == want.VhostSocket
}

// sameNet reports whether the VMM's net have is configured as want. It does
// not say whose it is (vmstate.Record.Attaching does): two attachments may
// have the same MAC address, and one without a MAC or an MTU leaves it to
// the VMM.
func sameNet(have, want chapi.NetConfig) bool {
	return (want.Mac == "" || have.Mac == want.Mac) && (want.Mtu == 0 || have.Mtu == want.Mtu) && have.NumQueues == want.NumQueues &&
		have.VhostUser == want.VhostUser && have.VhostSocket == want.VhostSocket
}

// linked reports whether name in dir links to target.
func linked(dir, name, target string) bool {
	cur, err := os.Readlink(filepath.Join(dir, name))
	return err == nil && cur == target
}

// volumeFileIs reports whether v's file in machine id's directory is v's:
// a link to its device, or to an empty disk of its size (or such a disk
// itself, from an earlier version).
func (s *Server) volumeFileIs(id string, v *machinev1alpha1.Volume) bool {
	dir := s.store.Dir(id)
	d := v.GetDevice()
	switch {
	case d.GetVhostUserBlkSocket() != "":
		return linked(dir, volumeFile(v), d.GetVhostUserBlkSocket())
	case d.GetBlockPath() != "":
		return linked(dir, volumeFile(v), d.GetBlockPath())
	default:
		path := filepath.Join(dir, volumeFile(v))
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			return fi.Size() == d.GetEmptyDisk().GetSizeBytes()
		}
		scratch := filepath.Join(s.scratchDir(id), volumeFile(v))
		fi, err := os.Stat(path)
		return linked(dir, volumeFile(v), scratch) && err == nil && fi.Size() == d.GetEmptyDisk().GetSizeBytes()
	}
}

// AttachVolume plugs a volume (vm.add-disk). It is idempotent; another
// volume of the same name is CONFLICT, and one still being detached
// UNAVAILABLE. A volume the VMM has but the record lacks (a crash between
// the two) is recorded when it is the same.
// While a live migration runs, an attach that is not done already is
// FAILED_PRECONDITION (refuseWhileMigrating).
func (s *Server) AttachVolume(ctx context.Context, req *machinev1alpha1.AttachVolumeRequest) (*machinev1alpha1.AttachVolumeResponse, error) {
	vol := req.GetVolume()
	if err := validateVolume(vol); err != nil {
		return nil, err
	}
	if err := checkRef(req.GetRef()); err != nil {
		return nil, err
	}
	_ = staleRequests(vol) // before the lock: readSetting
	unlock := s.lock(req.GetRef().GetId())
	defer unlock()
	rec, spec, live, err := s.plug(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	id := volumeID(vol.GetName())
	if slices.Contains(rec.Detaching, id) || !slices.ContainsFunc(spec.GetVolumes(), func(v *machinev1alpha1.Volume) bool { return v.GetName() == vol.GetName() }) {
		if err := refuseWhileMigrating(rec, "attaching volume "+vol.GetName()); err != nil {
			return nil, err
		}
	}
	if err := s.settle(ctx, rec, spec, id, "volume "+vol.GetName(), live); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(spec.GetVolumes(), func(v *machinev1alpha1.Volume) bool { return v.GetName() == vol.GetName() })
	if i >= 0 && !proto.Equal(spec.GetVolumes()[i], vol) {
		return nil, eristatus.Conflict("machine %s already has a different volume %s", rec.Ref.ID, vol.GetName())
	}
	// Plugged first, recorded then: a recorded volume is in the VMM.
	if live && i < 0 {
		c := s.client(rec.Ref.ID)
		info, err := c.Info(ctx)
		if err != nil {
			return nil, unavailable("machine %s: %v", rec.Ref.ID, err)
		}
		switch d := info.Disk(id); {
		case d != nil:
			// Plugged before a crash, never recorded; its file is checked
			// before it would be replaced.
			if !sameDisk(*d, diskConfig(vol)) || !s.volumeFileIs(rec.Ref.ID, vol) {
				return nil, eristatus.Conflict("machine %s already has a different volume %s", rec.Ref.ID, vol.GetName())
			}
		case info.Has(id):
			return nil, unavailable("volume %s is still being removed; retry", vol.GetName())
		default:
			if err := s.prepareVolume(rec.Ref.ID, vol); err != nil {
				return nil, statusOr(err, "volume %s: %v", vol.GetName(), err)
			}
			if err := staleRequests(vol); err != nil {
				return nil, unavailable("machine %s: volume %s is not plugged yet: %v", rec.Ref.ID, vol.GetName(), err)
			}
			// How it is opened is recorded first: a crash in between never
			// leaves a disk in the VMM that durableWrites does not count.
			d := diskConfig(vol)
			if rec.Disks == nil {
				rec.Disks = map[string]vmstate.Disk{}
			}
			rec.Disks[id] = openedAs(vol, &d)
			if err := s.store.Save(rec); err != nil {
				return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
			}
			if err := c.AddDisk(ctx, d); err != nil {
				if e := (*chapi.APIError)(nil); errors.As(err, &e) {
					// Refused: the VMM has no such disk.
					delete(rec.Disks, id)
					if err := s.store.Save(rec); err != nil {
						s.log.Warn("saving a machine", "id", rec.Ref.ID, "error", err)
					}
				}
				return nil, unavailable("adding volume %s: %v", vol.GetName(), err)
			}
		}
	} else if err := s.prepareVolume(rec.Ref.ID, vol); err != nil {
		return nil, statusOr(err, "volume %s: %v", vol.GetName(), err)
	}
	if i < 0 {
		spec.Volumes = append(spec.Volumes, proto.CloneOf(vol))
		if err := s.save(rec, spec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.AttachVolumeResponse{}, nil
}

// DetachVolume unplugs a volume (vm.remove-device). A running guest ejects
// it asynchronously: until it has, the volume stays in the record and in
// GetMachine, and DetachVolume is UNAVAILABLE, so the caller retries and
// unstages only once the guest let go of the disk. An unknown volume is no
// error; the boot volume is FAILED_PRECONDITION. A request naming an
// attachment_id releases only the volume of that attachment: one of
// another attachment_id is CONFLICT, and stays.
// While a live migration runs, so is the detach of a known volume
// (refuseWhileMigrating).
func (s *Server) DetachVolume(ctx context.Context, req *machinev1alpha1.DetachVolumeRequest) (*machinev1alpha1.DetachVolumeResponse, error) {
	if err := checkRef(req.GetRef()); err != nil {
		return nil, err
	}
	unlock := s.lock(req.GetRef().GetId())
	defer unlock()
	rec, spec, live, err := s.plug(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(spec.GetVolumes(), func(v *machinev1alpha1.Volume) bool { return v.GetName() == req.GetName() })
	if i < 0 {
		return &machinev1alpha1.DetachVolumeResponse{}, nil
	}
	if a := req.GetAttachmentId(); a != "" && spec.GetVolumes()[i].GetAttachmentId() != a {
		return nil, eristatus.Conflict("machine %s has volume %s of another attachment than %s", rec.Ref.ID, req.GetName(), a)
	}
	if req.GetName() == rec.Boot {
		return nil, failedPrecondition("volume %s is the boot volume of machine %s", req.GetName(), rec.Ref.ID)
	}
	if err := refuseWhileMigrating(rec, "detaching volume "+req.GetName()); err != nil {
		return nil, err
	}
	done, err := s.detach(ctx, rec, spec, volumeID(req.GetName()), live)
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, unavailable("volume %s is being removed; the guest has not ejected it yet; retry", req.GetName())
	}
	return &machinev1alpha1.DetachVolumeResponse{}, nil
}

// plugNet hot-plugs iface's device, once the record says whose it is
// (vmstate.Record.Attaching).
func (s *Server) plugNet(ctx context.Context, c *chapi.Client, rec *vmstate.Record, iface *machinev1alpha1.Interface) error {
	if rec.Attaching == nil {
		rec.Attaching = map[string]string{}
	}
	rec.Attaching[interfaceID(iface.GetName())] = iface.GetAttachmentId()
	if err := s.store.Save(rec); err != nil {
		return err
	}
	return s.addNet(ctx, c, iface)
}

// AttachInterface plugs an interface (vm.add-net, with the tap's
// descriptors). It is idempotent; another interface of the same name is
// CONFLICT, and one still being detached UNAVAILABLE. An interface the VMM
// has but the record lacks (a crash between the two) is recorded when it
// is the same, of the same attachment_id.
// While a live migration runs, an attach that is not done already is
// FAILED_PRECONDITION (refuseWhileMigrating).
func (s *Server) AttachInterface(ctx context.Context, req *machinev1alpha1.AttachInterfaceRequest) (*machinev1alpha1.AttachInterfaceResponse, error) {
	iface := req.GetInterface()
	if err := validateInterface(iface); err != nil {
		return nil, err
	}
	if err := checkRef(req.GetRef()); err != nil {
		return nil, err
	}
	unlock := s.lock(req.GetRef().GetId())
	defer unlock()
	rec, spec, live, err := s.plug(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	id, dir := interfaceID(iface.GetName()), s.store.Dir(rec.Ref.ID)
	if slices.Contains(rec.Detaching, id) || !slices.ContainsFunc(spec.GetInterfaces(), func(n *machinev1alpha1.Interface) bool { return n.GetName() == iface.GetName() }) {
		if err := refuseWhileMigrating(rec, "attaching interface "+iface.GetName()); err != nil {
			return nil, err
		}
	}
	if err := s.settle(ctx, rec, spec, id, "interface "+iface.GetName(), live); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(spec.GetInterfaces(), func(n *machinev1alpha1.Interface) bool { return n.GetName() == iface.GetName() })
	if i >= 0 && !proto.Equal(spec.GetInterfaces()[i], iface) {
		return nil, eristatus.Conflict("machine %s already has a different interface %s", rec.Ref.ID, iface.GetName())
	}
	vu := iface.GetDevice().GetVhostUser()
	relink := func() error {
		if vu == nil {
			return nil
		}
		if err := link(dir, interfaceFile(iface), vu.GetSocketPath()); err != nil {
			return unavailable("interface %s: %v", iface.GetName(), err)
		}
		return nil
	}
	// Plugged first, recorded then: a recorded interface is in the VMM.
	if live && i < 0 {
		c := s.client(rec.Ref.ID)
		info, err := c.Info(ctx)
		if err != nil {
			return nil, unavailable("machine %s: %v", rec.Ref.ID, err)
		}
		want, _ := netConfig(iface)
		switch n := info.Net(id); {
		case n != nil:
			// Plugged before a crash, never recorded.
			att, ok := rec.Attaching[id]
			if !ok || att != iface.GetAttachmentId() || !sameNet(*n, want) || (vu != nil && !linked(dir, interfaceFile(iface), vu.GetSocketPath())) {
				return nil, eristatus.Conflict("machine %s already has a different interface %s", rec.Ref.ID, iface.GetName())
			}
		case info.Has(id):
			return nil, unavailable("interface %s is still being removed; retry", iface.GetName())
		default:
			if err := relink(); err != nil {
				return nil, err
			}
			if err := s.plugNet(ctx, c, rec, iface); err != nil {
				return nil, unavailable("adding interface %s: %v", iface.GetName(), err)
			}
		}
	} else if err := relink(); err != nil {
		return nil, err
	}
	if i < 0 {
		spec.Interfaces = append(spec.Interfaces, proto.CloneOf(iface))
		delete(rec.Attaching, id)
		if err := s.save(rec, spec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.AttachInterfaceResponse{}, nil
}

// DetachInterface unplugs an interface; like DetachVolume, it is
// UNAVAILABLE until the guest ejected it. An unknown interface is no
// error; a request naming an attachment_id releases only the interface of
// that attachment, and one of another attachment_id is CONFLICT, and stays.
// While a live migration runs, the detach of a known interface is
// FAILED_PRECONDITION (refuseWhileMigrating).
func (s *Server) DetachInterface(ctx context.Context, req *machinev1alpha1.DetachInterfaceRequest) (*machinev1alpha1.DetachInterfaceResponse, error) {
	if err := checkRef(req.GetRef()); err != nil {
		return nil, err
	}
	unlock := s.lock(req.GetRef().GetId())
	defer unlock()
	rec, spec, live, err := s.plug(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(spec.GetInterfaces(), func(n *machinev1alpha1.Interface) bool { return n.GetName() == req.GetName() })
	if i < 0 {
		return &machinev1alpha1.DetachInterfaceResponse{}, nil
	}
	if a := req.GetAttachmentId(); a != "" && spec.GetInterfaces()[i].GetAttachmentId() != a {
		return nil, eristatus.Conflict("machine %s has interface %s of another attachment than %s", rec.Ref.ID, req.GetName(), a)
	}
	if err := refuseWhileMigrating(rec, "detaching interface "+req.GetName()); err != nil {
		return nil, err
	}
	done, err := s.detach(ctx, rec, spec, interfaceID(req.GetName()), live)
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, unavailable("interface %s is being removed; the guest has not ejected it yet; retry", req.GetName())
	}
	return &machinev1alpha1.DetachInterfaceResponse{}, nil
}
