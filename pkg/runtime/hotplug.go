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

// AttachVolume plugs a volume (vm.add-disk). It is idempotent; another
// volume of the same name is CONFLICT.
func (s *Server) AttachVolume(ctx context.Context, req *machinev1alpha1.AttachVolumeRequest) (*machinev1alpha1.AttachVolumeResponse, error) {
	vol := req.GetVolume()
	if err := validateVolume(vol); err != nil {
		return nil, err
	}
	unlock := s.lock(req.GetRef().GetId())
	defer unlock()
	rec, spec, live, err := s.plug(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(spec.GetVolumes(), func(v *machinev1alpha1.Volume) bool { return v.GetName() == vol.GetName() })
	if i >= 0 && !proto.Equal(spec.GetVolumes()[i], vol) {
		return nil, eristatus.Conflict("machine %s already has a different volume %s", rec.Ref.ID, vol.GetName())
	}
	if err := prepareVolume(s.store.Dir(rec.Ref.ID), vol); err != nil {
		return nil, unavailable("volume %s: %v", vol.GetName(), err)
	}
	// Plugged first, recorded then: a recorded volume is in the VMM.
	if live && i < 0 {
		err := s.client(rec.Ref.ID).AddDisk(ctx, diskConfig(vol))
		switch {
		case errors.Is(err, chapi.ErrDuplicateID):
			// A detached volume of that name the guest has not ejected yet.
			return nil, unavailable("volume %s is still being removed; retry", vol.GetName())
		case err != nil:
			return nil, unavailable("adding volume %s: %v", vol.GetName(), err)
		}
	}
	if i < 0 {
		spec.Volumes = append(spec.Volumes, proto.CloneOf(vol))
		if err := s.save(rec, spec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.AttachVolumeResponse{}, nil
}

// DetachVolume unplugs a volume (vm.remove-device); a running guest ejects
// it asynchronously. An unknown volume is no error; the boot volume is
// FAILED_PRECONDITION.
func (s *Server) DetachVolume(ctx context.Context, req *machinev1alpha1.DetachVolumeRequest) (*machinev1alpha1.DetachVolumeResponse, error) {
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
	if req.GetName() == rec.Boot {
		return nil, failedPrecondition("volume %s is the boot volume of machine %s", req.GetName(), rec.Ref.ID)
	}
	if live {
		if err := s.client(rec.Ref.ID).RemoveDevice(ctx, volumeID(req.GetName())); err != nil && !errors.Is(err, chapi.ErrNoDevice) {
			return nil, unavailable("removing volume %s: %v", req.GetName(), err)
		}
	}
	vol := spec.Volumes[i]
	spec.Volumes = slices.Delete(spec.Volumes, i, i+1)
	if err := s.save(rec, spec); err != nil {
		return nil, err
	}
	removeVolume(s.store.Dir(rec.Ref.ID), vol)
	return &machinev1alpha1.DetachVolumeResponse{}, nil
}

// AttachInterface plugs an interface (vm.add-net, with the tap's
// descriptors). It is idempotent; another interface of the same name is
// CONFLICT.
func (s *Server) AttachInterface(ctx context.Context, req *machinev1alpha1.AttachInterfaceRequest) (*machinev1alpha1.AttachInterfaceResponse, error) {
	iface := req.GetInterface()
	if err := validateInterface(iface); err != nil {
		return nil, err
	}
	unlock := s.lock(req.GetRef().GetId())
	defer unlock()
	rec, spec, live, err := s.plug(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(spec.GetInterfaces(), func(n *machinev1alpha1.Interface) bool { return n.GetName() == iface.GetName() })
	if i >= 0 && !proto.Equal(spec.GetInterfaces()[i], iface) {
		return nil, eristatus.Conflict("machine %s already has a different interface %s", rec.Ref.ID, iface.GetName())
	}
	if vu := iface.GetDevice().GetVhostUser(); vu != nil {
		if err := link(s.store.Dir(rec.Ref.ID), interfaceFile(iface), vu.GetSocketPath()); err != nil {
			return nil, unavailable("interface %s: %v", iface.GetName(), err)
		}
	}
	// Plugged first, recorded then: a recorded interface is in the VMM.
	if live && i < 0 {
		err := s.addNet(ctx, s.client(rec.Ref.ID), iface)
		switch {
		case errors.Is(err, chapi.ErrDuplicateID):
			return nil, unavailable("interface %s is still being removed; retry", iface.GetName())
		case err != nil:
			return nil, unavailable("adding interface %s: %v", iface.GetName(), err)
		}
	}
	if i < 0 {
		spec.Interfaces = append(spec.Interfaces, proto.CloneOf(iface))
		if err := s.save(rec, spec); err != nil {
			return nil, err
		}
	}
	return &machinev1alpha1.AttachInterfaceResponse{}, nil
}

// DetachInterface unplugs an interface. An unknown interface is no error.
func (s *Server) DetachInterface(ctx context.Context, req *machinev1alpha1.DetachInterfaceRequest) (*machinev1alpha1.DetachInterfaceResponse, error) {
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
	if live {
		if err := s.client(rec.Ref.ID).RemoveDevice(ctx, interfaceID(req.GetName())); err != nil && !errors.Is(err, chapi.ErrNoDevice) {
			return nil, unavailable("removing interface %s: %v", req.GetName(), err)
		}
	}
	iface := spec.Interfaces[i]
	spec.Interfaces = slices.Delete(spec.Interfaces, i, i+1)
	if err := s.save(rec, spec); err != nil {
		return nil, err
	}
	if iface.GetDevice().GetVhostUser() != nil {
		_ = os.Remove(filepath.Join(s.store.Dir(rec.Ref.ID), interfaceFile(iface)))
	}
	return &machinev1alpha1.DetachInterfaceResponse{}, nil
}
