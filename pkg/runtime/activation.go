// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

func watchable(rec *vmstate.Record, info *chapi.VmInfo) bool {
	if m := rec.Migration; m != nil && m.Phase != phaseFailed && m.Phase != phaseCancelled {
		return false
	}
	return rec.VMM == PinnedVMM && rec.Mode == subject.Active && rec.Created && rec.Booted &&
		rec.Booting == nil && !rec.BootWaits && rec.Standstill == nil && rec.StopDeadline.IsZero() && !rec.HardStop &&
		(rec.Receive == nil || rec.Receive.State == vmstate.Promoted) && info.State == chapi.StateRunning
}

// Only a boot or a promotion establishes a history. An older daemon
// can leave a completed removal out of the record while the VMM still
// has events for the previous occupant of the slot queued.
func (s *Server) beginDriverHistory(rec *vmstate.Record) {
	rec.DriverWatches = nil
	rec.DriverHistory = chapi.EventPosition{}
	if rec.VMM == PinnedVMM {
		rec.DriverHistory = chapi.ReadDeviceHistory(filepath.Join(s.store.Dir(rec.Ref.ID), eventsFile)).Position()
	}
	s.clockMu.Lock()
	delete(s.monitorEnds, rec.Ref.ID)
	s.clockMu.Unlock()
}

func tracksDrivers(rec *vmstate.Record) bool {
	return rec.DriverHistory.Bytes > 0 && rec.VMM == PinnedVMM
}

// A retry can record a plug or a removal without reading the monitor.
// Carry the latest trusted position into that save too. Never revive a
// discarded history, even if a previous position is still in memory.
func (s *Server) restoreDriverPosition(rec *vmstate.Record) {
	if !tracksDrivers(rec) {
		return
	}
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	if last := s.monitorEnds[rec.Ref.ID]; last.Bytes > rec.DriverHistory.Bytes {
		rec.DriverHistory = last
	}
}

// The machine lock serializes observations. A Get or a List records
// the last complete read in memory. An add or a removal carries the new
// position into its existing save. Losing even a later part of the log
// can lose the activation of an earlier device.
func (s *Server) deviceHistory(rec *vmstate.Record) *chapi.DeviceHistory {
	if !tracksDrivers(rec) {
		return nil
	}
	// A repeated Promote observes a record loaded directly from the store.
	s.restoreDriverPosition(rec)
	id := rec.Ref.ID
	h := chapi.ReadDeviceHistory(filepath.Join(s.store.Dir(id), eventsFile))
	if !h.Includes(rec.DriverHistory) || h.Boots() < rec.DriverBoots {
		return nil
	}
	rec.DriverHistory = h.Position()
	s.clockMu.Lock()
	if s.monitorEnds == nil {
		s.monitorEnds = map[string]chapi.EventPosition{}
	}
	s.monitorEnds[id] = rec.DriverHistory
	s.clockMu.Unlock()
	return h
}

// Bound the markers for devices whose removal was never seen. A missing
// marker could let a late activation count towards a later occupant.
func track(rec *vmstate.Record, id string, w vmstate.DriverWatch) {
	if rec.DriverHistory.Bytes == 0 {
		return
	}
	if _, exists := rec.DriverWatches[id]; !exists && len(rec.DriverWatches) >= 2*maxDevices {
		rec.DriverWatches = nil
		rec.DriverHistory = chapi.EventPosition{}
		return
	}
	if rec.DriverWatches == nil {
		rec.DriverWatches = map[string]vmstate.DriverWatch{}
	}
	rec.DriverWatches[id] = w
}

// Record the position before the first remove call, even for a boot
// device. Checking only vm.info is too early. The monitor writes later.
func (s *Server) watchRemoval(rec *vmstate.Record, id string) {
	if !tracksDrivers(rec) {
		return
	}
	if w, ok := rec.DriverWatches[id]; ok && w.Removal() {
		return
	}
	track(rec, id, vmstate.DriverWatch{From: s.deviceHistory(rec).Position()})
}

// A failed add that the VMM confirms is absent no longer needs its
// watch. Keep a marker if a previous occupant was still unaccounted for.
func discardWatch(rec *vmstate.Record, id string) {
	if !rec.DriverWatches[id].Removal() {
		delete(rec.DriverWatches, id)
	}
}

// An earlier runtime can have sent the remove without recording the
// position. Do not trust any later activation at that id in this boot.
func finishRemoval(rec *vmstate.Record, id string, live bool) {
	w, ok := rec.DriverWatches[id]
	if ok && w.Removal() {
		return
	}
	delete(rec.DriverWatches, id)
	if live && rec.VMM == PinnedVMM {
		track(rec, id, vmstate.DriverWatch{})
	}
}

// Save the position with Attaching. The guest can activate the device
// before the VMM answers the add.
func (s *Server) watchAdd(rec *vmstate.Record, info *chapi.VmInfo, id, attachment string, supported bool) {
	if !tracksDrivers(rec) {
		return
	}
	h := s.deviceHistory(rec)
	for dev, w := range rec.DriverWatches {
		if w.Removal() && h.Removed(w.From, dev) {
			delete(rec.DriverWatches, dev)
		}
	}
	if w, ok := rec.DriverWatches[id]; ok && w.Removal() {
		// This add raced the last removal. A later removal event could
		// belong to either occupant, so skip this slot for this boot.
		rec.DriverWatches[id] = vmstate.DriverWatch{}
		return
	}
	delete(rec.DriverWatches, id)
	if !supported || attachment == "" || !watchable(rec, info) || h == nil {
		return
	}
	track(rec, id, vmstate.DriverWatch{AttachmentID: attachment, From: rec.DriverHistory})
}

// The same host monotonic clock spans a restart of the runtime, and a
// wall clock correction cannot take the grace away.
func (s *Server) sinceBoot() time.Duration {
	if s.activationNow != nil {
		return s.activationNow()
	}
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}

// confirmAdd runs once, when the device first enters the spec. If a
// reply was lost, measuring from the later confirmation gives more time.
func (s *Server) confirmAdd(rec *vmstate.Record, id string) {
	if w, ok := rec.DriverWatches[id]; ok && !w.Removal() {
		w.Confirmed = s.sinceBoot()
		rec.DriverWatches[id] = w
	}
}

func activation(h *chapi.DeviceHistory, id string, w vmstate.DriverWatch, now time.Duration) machinev1alpha1.GuestActivation {
	active, known := h.Activated(w.From, id)
	switch {
	case active:
		return machinev1alpha1.GuestActivation_GUEST_ACTIVATION_OBSERVED
	case known && w.Confirmed > 0 && now-w.Confirmed >= 30*time.Second:
		return machinev1alpha1.GuestActivation_GUEST_ACTIVATION_NOT_OBSERVED
	default:
		return machinev1alpha1.GuestActivation_GUEST_ACTIVATION_UNSPECIFIED
	}
}

func currentWatch(rec *vmstate.Record, id, attachment string) (vmstate.DriverWatch, bool) {
	w := rec.DriverWatches[id]
	_, adding := rec.Attaching[id]
	return w, attachment != "" && w.AttachmentID == attachment && !adding && !slices.Contains(rec.Detaching, id)
}

type driverReport struct {
	rec     *vmstate.Record
	now     time.Duration
	history *chapi.DeviceHistory
	devices map[string]int
}

// Removal markers alone need no reads on a Get or a List.
func hasDriverWatches(rec *vmstate.Record) bool {
	for _, w := range rec.DriverWatches {
		if !w.Removal() {
			return true
		}
	}
	return false
}

// reportActivation takes one reading per VM. Both kinds share the VMM
// device namespace, but each has its own ERI attachment IDs.
func (s *Server) reportActivation(rec *vmstate.Record, m *machinev1alpha1.Machine, info *chapi.VmInfo) {
	if !hasDriverWatches(rec) || !watchable(rec, info) {
		return
	}
	// Read the events after the clock so the whole grace is covered.
	r := driverReport{rec: rec, now: s.sinceBoot(), devices: map[string]int{}}
	r.history = s.deviceHistory(rec)
	if r.history == nil {
		return
	}
	for _, d := range info.Config.Disks {
		r.devices[d.ID]++
	}
	for _, n := range info.Config.Net {
		r.devices[n.ID]++
	}
	m.VolumeActivation = observations(r, m.GetVolumes(), volumeID, func(id string, v *machinev1alpha1.Volume) bool {
		d := info.Disk(id)
		disk, opened := rec.Disks[id]
		return d != nil && opened && v.GetDevice().GetBlockPath() != "" &&
			sameDisk(*d, diskConfigWithDirect(v, disk.Direct)) && s.volumeFileIs(rec.Ref.ID, v)
	})
	m.InterfaceActivation = observations(r, m.GetInterfaces(), interfaceID, func(id string, i *machinev1alpha1.Interface) bool {
		n := info.Net(id)
		want, _ := netConfig(i)
		return n != nil && i.GetDevice().GetTap() != nil && sameNet(*n, want)
	})
}

type attachment interface {
	GetName() string
	GetAttachmentId() string
}

func observations[T attachment](r driverReport, devices []T, idOf func(string) string, matches func(string, T) bool) map[string]machinev1alpha1.GuestActivation {
	counts := map[string]int{}
	for _, d := range devices {
		counts[d.GetAttachmentId()]++
	}
	var out map[string]machinev1alpha1.GuestActivation
	for _, d := range devices {
		id, grant := idOf(d.GetName()), d.GetAttachmentId()
		w, ok := currentWatch(r.rec, id, grant)
		if !ok || counts[grant] != 1 || r.devices[id] != 1 || !matches(id, d) {
			continue
		}
		if a := activation(r.history, id, w, r.now); a != 0 {
			if out == nil {
				out = map[string]machinev1alpha1.GuestActivation{}
			}
			out[grant] = a
		}
	}
	return out
}
