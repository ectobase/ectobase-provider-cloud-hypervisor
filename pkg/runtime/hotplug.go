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

// plug loads ref's record for a hot-plug: an epoch-checked, ACTIVE
// machine. It also reports whether the VMM has its VM, so the device is plugged
// now (hot while the VM runs, cold while it is off); otherwise it is only
// recorded. A VMM may have the VM although its creation is not on record: a crash
// may have come between the two.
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
	st, err := s.cfg.Launcher.Status(ctx, ref.GetId())
	if err != nil {
		return nil, nil, false, unavailable("%v", err)
	}
	live := st.State == launcher.Running
	if live && !rec.Created {
		_, err := s.client(ref.GetId()).Info(ctx)
		if err != nil && !errors.Is(err, chapi.ErrNotCreated) {
			return nil, nil, false, unavailable("machine %s: %v", ref.GetId(), err)
		}
		live = err == nil
	}
	return rec, spec, live, nil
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
// directory once the guest ejected it. What the VMM has counts, whether the
// spec has the device or not. done is false while the guest has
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
				s.watchRemoval(rec, devID)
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
	finishRemoval(rec, devID, live)
	spec.Volumes = slices.DeleteFunc(spec.Volumes, func(v *machinev1alpha1.Volume) bool { return volumeID(v.GetName()) == devID })
	spec.Interfaces = slices.DeleteFunc(spec.Interfaces, func(i *machinev1alpha1.Interface) bool { return interfaceID(i.GetName()) == devID })
	rec.Detaching = slices.DeleteFunc(rec.Detaching, func(id string) bool { return id == devID })
	delete(rec.Attaching, devID)
	delete(rec.Disks, devID)
	if err := s.save(rec, spec); err != nil {
		return false, err
	}
	// Its file, a device or a socket (volumeFile, interfaceFile).
	for _, kind := range []string{".blk", ".sock"} {
		_ = os.Remove(filepath.Join(s.store.Dir(rec.Ref.ID), devID+kind))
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

// sameDisk reports whether the VMM's disk have is configured as want. Whose it is,
// vmstate.Record.Attaching says.
func sameDisk(have, want chapi.DiskConfig) bool {
	return have.Path == want.Path && have.Readonly == want.Readonly && have.Direct == want.Direct &&
		have.VhostUser == want.VhostUser && have.VhostSocket == want.VhostSocket && have.Serial == want.Serial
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

// volumeFileIs reports whether v's file in machine id's directory is v's: a
// link to its device.
func (s *Server) volumeFileIs(id string, v *machinev1alpha1.Volume) bool {
	return linked(s.store.Dir(id), volumeFile(v), volumePath(v))
}

// noSlot refuses what of machine rec for want of a slot (maxDevices).
func noSlot(rec *vmstate.Record, what string) error {
	return eristatus.InsufficientCapacity("machine %s has no free PCI slot for %s: volumes and interfaces together can be %d", rec.Ref.ID, what, maxDevices)
}

// plugDisk hot-plugs vol, once the record says whose it is
// (vmstate.Record.Attaching) and how the VMM opens it: a crash in between never
// leaves a disk in the VMM that durableWrites does not count.
//
// What vm.add-disk answers does not say whether the VMM has the disk: it may fail
// after the disk is in, and an answer can be lost. So after an error the VMM is asked.
// It serves one request after the other: its answer comes after that vm.add-disk,
// also if this process, or the one before it, no longer waited for it. A disk that it
// lacks does not appear later.
func (s *Server) plugDisk(ctx context.Context, c *chapi.Client, rec *vmstate.Record, vol *machinev1alpha1.Volume) error {
	id, d := volumeID(vol.GetName()), diskConfig(vol)
	if rec.Attaching == nil {
		rec.Attaching = map[string]string{}
	}
	if rec.Disks == nil {
		rec.Disks = map[string]vmstate.Disk{}
	}
	rec.Attaching[id], rec.Disks[id] = vol.GetAttachmentId(), openedAs(vol, &d)
	if err := s.store.Save(rec); err != nil {
		return err
	}
	err := c.AddDisk(ctx, d)
	if err == nil {
		return nil
	}
	info, ierr := c.Info(ctx)
	switch {
	case ierr != nil:
		return fmt.Errorf("%w; and whether the VMM has the disk is not known: %w", err, ierr)
	case info.Disk(id) != nil:
		s.log.Warn("the VMM has a disk whose plug it answered with an error", "id", rec.Ref.ID, "device", id, "error", err)
		return nil
	case info.Has(id):
		return err
	}
	delete(rec.Attaching, id)
	discardWatch(rec, id)
	delete(rec.Disks, id)
	if serr := s.store.Save(rec); serr != nil {
		s.log.Warn("saving a machine", "id", rec.Ref.ID, "error", serr)
	}
	return err
}

// AttachVolume plugs a volume (vm.add-disk). It is idempotent; another
// volume of the same name is CONFLICT, and one still being detached
// UNAVAILABLE. A volume the VMM has but the record lacks (a crash between
// the two) is recorded when it is the same, of the same attachment_id.
// A call with a lower order than a DetachVolume that has arrived was sent
// before it, and is FAILED_PRECONDITION: so a repeat is safe
// (eri.ectobase.dev/safe-retry). Without a free slot it is
// INSUFFICIENT_CAPACITY.
// While a live migration runs, an attach that is not done already is
// FAILED_PRECONDITION (refuseWhileMigrating).
func (s *Server) AttachVolume(ctx context.Context, req *machinev1alpha1.AttachVolumeRequest) (*machinev1alpha1.AttachVolumeResponse, error) {
	vol := req.GetVolume()
	if err := validateVolume(vol); err != nil {
		return nil, err
	}
	if err := checkOrder(req); err != nil {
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
	if req.GetOrder() < rec.VolumeOrder {
		return nil, failedPrecondition("AttachVolume %d of volume %s comes later than DetachVolume %d of machine %s: if the volume is still wanted, a new call attaches it", req.GetOrder(), vol.GetName(), rec.VolumeOrder, rec.Ref.ID)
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
	if !live && i < 0 && len(spec.GetVolumes())+len(spec.GetInterfaces()) >= maxDevices {
		return nil, noSlot(rec, "volume "+vol.GetName())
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
			if att, ok := rec.Attaching[id]; !ok || att != vol.GetAttachmentId() || !sameDisk(*d, diskConfig(vol)) || !s.volumeFileIs(rec.Ref.ID, vol) {
				return nil, eristatus.Conflict("machine %s already has a different volume %s", rec.Ref.ID, vol.GetName())
			}
		case info.Has(id):
			return nil, unavailable("volume %s is still being removed; retry", vol.GetName())
		case info.FreeSlots() <= 0:
			return nil, noSlot(rec, "volume "+vol.GetName())
		default:
			if err := s.prepareVolume(rec.Ref.ID, vol); err != nil {
				return nil, unavailable("volume %s: %v", vol.GetName(), err)
			}
			if err := staleRequests(vol); err != nil {
				return nil, unavailable("machine %s: volume %s is not plugged yet: %v", rec.Ref.ID, vol.GetName(), err)
			}
			s.watchAdd(rec, info, id, vol.GetAttachmentId(), vol.GetDevice().GetBlockPath() != "")
			if err := s.plugDisk(ctx, c, rec, vol); err != nil {
				return nil, unavailable("adding volume %s: %v", vol.GetName(), err)
			}
		}
	} else if err := s.prepareVolume(rec.Ref.ID, vol); err != nil {
		return nil, unavailable("volume %s: %v", vol.GetName(), err)
	}
	if i < 0 {
		spec.Volumes = append(spec.Volumes, proto.CloneOf(vol))
		s.confirmAdd(rec, id)
		delete(rec.Attaching, id)
		if err := s.save(rec, spec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.AttachVolumeResponse{}, nil
}

// checkOrder refuses a call on a volume without an order.
func checkOrder(req interface{ GetOrder() uint64 }) error {
	if req.GetOrder() == 0 {
		return status.Error(codes.InvalidArgument, "order must not be 0")
	}
	return nil
}

// holds reports whether the machine has device devID, and of which attachment it is, if that is
// known. inSpec is its attachment_id in the record's spec, nil if the spec lacks it. Then the VMM
// is asked: a crash may have come between the plug and its record.
func (s *Server) holds(ctx context.Context, rec *vmstate.Record, devID string, inSpec *string, live bool) (whose string, known, has bool, err error) {
	if inSpec != nil {
		return *inSpec, true, true, nil
	}
	whose, known = rec.Attaching[devID]
	if !live {
		return whose, known, false, nil
	}
	info, err := s.client(rec.Ref.ID).Info(ctx)
	if err != nil {
		return "", false, false, unavailable("machine %s: %v", rec.Ref.ID, err)
	}
	return whose, known, info.Has(devID), nil
}

// DetachVolume unplugs a volume (vm.remove-device). A running guest ejects
// it asynchronously: until it has, the volume stays in the record and in
// GetMachine, and DetachVolume is UNAVAILABLE, so the caller retries and
// unstages only once the guest let go of the disk. The VMM says whether it has
// the volume, also when the record lacks it: a crash may have come between
// the plug and its record. One that neither has is no error; the boot volume is
// FAILED_PRECONDITION. A request naming an attachment_id releases only the volume
// of that attachment: one of another attachment_id is CONFLICT, and stays.
// While a live migration runs, the detach of a volume that the machine has
// is FAILED_PRECONDITION (refuseWhileMigrating).
//
// Its order is on record before anything else is done: no AttachVolume sent
// before it is taken any more.
func (s *Server) DetachVolume(ctx context.Context, req *machinev1alpha1.DetachVolumeRequest) (*machinev1alpha1.DetachVolumeResponse, error) {
	if err := checkOrder(req); err != nil {
		return nil, err
	}
	if !vmstate.ValidID(req.GetName()) {
		return nil, status.Errorf(codes.InvalidArgument, "volume name %q is not valid", req.GetName())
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
	if req.GetOrder() > rec.VolumeOrder {
		rec.VolumeOrder = req.GetOrder()
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	id := volumeID(req.GetName())
	var inSpec *string
	if i := slices.IndexFunc(spec.GetVolumes(), func(v *machinev1alpha1.Volume) bool { return v.GetName() == req.GetName() }); i >= 0 {
		inSpec = &spec.GetVolumes()[i].AttachmentId
	}
	whose, known, has, err := s.holds(ctx, rec, id, inSpec, live)
	if err != nil {
		return nil, err
	}
	if !has {
		// What is left on record of a plug that did not happen goes.
		if _, err := s.detach(ctx, rec, spec, id, false); err != nil {
			return nil, err
		}
		return &machinev1alpha1.DetachVolumeResponse{}, nil
	}
	if a := req.GetAttachmentId(); a != "" && known && whose != a {
		return nil, eristatus.Conflict("machine %s has volume %s of another attachment than %s", rec.Ref.ID, req.GetName(), a)
	}
	if req.GetName() == rec.Boot {
		return nil, failedPrecondition("volume %s is the boot volume of machine %s", req.GetName(), rec.Ref.ID)
	}
	if err := refuseWhileMigrating(rec, "detaching volume "+req.GetName()); err != nil {
		return nil, err
	}
	done, err := s.detach(ctx, rec, spec, id, live)
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, unavailable("volume %s is being removed; the guest has not ejected it yet; retry", req.GetName())
	}
	return &machinev1alpha1.DetachVolumeResponse{}, nil
}

// plugNet hot-plugs iface's device, once the record says whose it is
// (vmstate.Record.Attaching). After an error the VMM is asked whether it has the
// device, for the reasons that plugDisk names.
func (s *Server) plugNet(ctx context.Context, c *chapi.Client, rec *vmstate.Record, iface *machinev1alpha1.Interface) error {
	id := interfaceID(iface.GetName())
	if rec.Attaching == nil {
		rec.Attaching = map[string]string{}
	}
	rec.Attaching[id] = iface.GetAttachmentId()
	if err := s.store.Save(rec); err != nil {
		return err
	}
	err := s.addNet(ctx, c, iface)
	if err == nil {
		return nil
	}
	info, ierr := c.Info(ctx)
	switch {
	case ierr != nil:
		return fmt.Errorf("%w; and whether the VMM has the interface is not known: %w", err, ierr)
	case info.Net(id) != nil:
		s.log.Warn("the VMM has an interface whose plug it answered with an error", "id", rec.Ref.ID, "device", id, "error", err)
		return nil
	case info.Has(id):
		return err
	}
	delete(rec.Attaching, id)
	discardWatch(rec, id)
	if serr := s.store.Save(rec); serr != nil {
		s.log.Warn("saving a machine", "id", rec.Ref.ID, "error", serr)
	}
	return err
}

// AttachInterface plugs an interface (vm.add-net, with the tap's
// descriptors). It is idempotent; another interface of the same name is
// CONFLICT, and one still being detached UNAVAILABLE. An interface the VMM
// has but the record lacks (a crash between the two) is recorded when it
// is the same, of the same attachment_id.
// One whose attachment_id a DetachInterface named is FAILED_PRECONDITION: the
// call was sent before that one. So a repeat is safe (eri.ectobase.dev/safe-retry).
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
	if a := iface.GetAttachmentId(); a != "" && slices.Contains(rec.DetachedInterfaces, a) {
		return nil, failedPrecondition("attachment %s of interface %s was detached from machine %s, and never comes back; a new one can", a, iface.GetName(), rec.Ref.ID)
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
	if !live && i < 0 && len(spec.GetVolumes())+len(spec.GetInterfaces()) >= maxDevices {
		return nil, noSlot(rec, "interface "+iface.GetName())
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
		case info.FreeSlots() <= 0:
			return nil, noSlot(rec, "interface "+iface.GetName())
		default:
			if err := relink(); err != nil {
				return nil, err
			}
			s.watchAdd(rec, info, id, iface.GetAttachmentId(), iface.GetDevice().GetTap() != nil)
			if err := s.plugNet(ctx, c, rec, iface); err != nil {
				return nil, unavailable("adding interface %s: %v", iface.GetName(), err)
			}
		}
	} else if err := relink(); err != nil {
		return nil, err
	}
	if i < 0 {
		spec.Interfaces = append(spec.Interfaces, proto.CloneOf(iface))
		s.confirmAdd(rec, id)
		delete(rec.Attaching, id)
		if err := s.save(rec, spec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.AttachInterfaceResponse{}, nil
}

// DetachInterface unplugs an interface. Like DetachVolume, it is UNAVAILABLE
// until the guest ejected it, and asks the VMM about an interface that the
// record lacks. One that neither has is no error. A request naming an
// attachment_id releases only the interface of that attachment: one of another
// attachment_id is CONFLICT, and stays.
// While a live migration runs, the detach of an interface that the machine has
// is FAILED_PRECONDITION (refuseWhileMigrating).
//
// The attachment_id is on record before anything else is done: no
// AttachInterface of it is taken any more.
func (s *Server) DetachInterface(ctx context.Context, req *machinev1alpha1.DetachInterfaceRequest) (*machinev1alpha1.DetachInterfaceResponse, error) {
	if !vmstate.ValidID(req.GetName()) {
		return nil, status.Errorf(codes.InvalidArgument, "interface name %q is not valid", req.GetName())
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
	if a := req.GetAttachmentId(); a != "" && !slices.Contains(rec.DetachedInterfaces, a) {
		rec.DetachedInterfaces = append(rec.DetachedInterfaces, a)
		if err := s.store.Save(rec); err != nil {
			return nil, unavailable("saving machine %s: %v", rec.Ref.ID, err)
		}
	}
	id := interfaceID(req.GetName())
	var inSpec *string
	if i := slices.IndexFunc(spec.GetInterfaces(), func(n *machinev1alpha1.Interface) bool { return n.GetName() == req.GetName() }); i >= 0 {
		inSpec = &spec.GetInterfaces()[i].AttachmentId
	}
	whose, known, has, err := s.holds(ctx, rec, id, inSpec, live)
	if err != nil {
		return nil, err
	}
	if !has {
		// What is left on record of a plug that did not happen goes.
		if _, err := s.detach(ctx, rec, spec, id, false); err != nil {
			return nil, err
		}
		return &machinev1alpha1.DetachInterfaceResponse{}, nil
	}
	if a := req.GetAttachmentId(); a != "" && known && whose != a {
		return nil, eristatus.Conflict("machine %s has interface %s of another attachment than %s", rec.Ref.ID, req.GetName(), a)
	}
	if err := refuseWhileMigrating(rec, "detaching interface "+req.GetName()); err != nil {
		return nil, err
	}
	done, err := s.detach(ctx, rec, spec, id, live)
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, unavailable("interface %s is being removed; the guest has not ejected it yet; retry", req.GetName())
	}
	return &machinev1alpha1.DetachInterfaceResponse{}, nil
}
