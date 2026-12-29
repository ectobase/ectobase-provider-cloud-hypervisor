// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// The guest may activate a disk before the API answers its add.
// The server, its record, and the HTTP client are the real ones.
type activationVM struct {
	*standing
	mu         sync.Mutex
	info       chapi.VmInfo
	onAdd      func(string)
	lostAnswer bool
}

func activeGuest(t *testing.T) *activationVM {
	t.Helper()
	store, err := vmstate.Open(chtest.ShortDir(t, "act-"))
	if err != nil {
		t.Fatal(err)
	}
	p := &standing{t: t, store: store, ref: ref(standingID, "machine-1", 1)}
	p.units = killUnits{fail: new(int), fakeUnits: &fakeUnits{st: map[string]launcher.Status{standingID: {State: launcher.Running}}}}
	rec := &vmstate.Record{Ref: vmstate.Ref{ID: standingID, MachineID: "machine-1", Epoch: 1}, Mode: subject.Active, Created: true, Booted: true, VMM: PinnedVMM}
	if err := rec.SetMachineSpec(spec("")); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	dir := store.Dir(standingID)
	writeEvents(t, filepath.Join(dir, eventsFile), "booted")
	rec.DriverHistory = chapi.ReadDeviceHistory(filepath.Join(dir, eventsFile)).Position()
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	v := &activationVM{standing: p, info: chapi.VmInfo{State: chapi.StateRunning}}
	ln, err := net.Listen("unix", filepath.Join(dir, apiSocket))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: v, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	p.start()
	return v
}

func (v *activationVM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/vmm.ping":
		_ = json.NewEncoder(w).Encode(chapi.PingResponse{Version: strings.TrimPrefix(PinnedVMM, "cloud-hypervisor v")})
	case "/api/v1/vm.boot":
		// The monitor may still be catching up when vm.boot answers.
		v.info.State = chapi.StateRunning
		w.WriteHeader(http.StatusNoContent)
	case "/api/v1/vm.info":
		if v.lostAnswer {
			v.lostAnswer = false
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(v.info)
	case "/api/v1/vm.add-disk":
		var d chapi.DiskConfig
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			http.Error(w, "bad disk", http.StatusBadRequest)
			return
		}
		v.info.Config.Disks = append(v.info.Config.Disks, d)
		if v.onAdd != nil {
			v.onAdd(d.ID)
		}
		if v.lostAnswer {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	case "/api/v1/vm.remove-device":
		var d chapi.DeviceID
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			http.Error(w, "bad removal", http.StatusBadRequest)
			return
		}
		v.info.Config.Disks = slices.DeleteFunc(v.info.Config.Disks, func(old chapi.DiskConfig) bool { return old.ID == d.ID })
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

const (
	silent    = machinev1alpha1.GuestActivation_GUEST_ACTIVATION_NOT_OBSERVED
	activated = machinev1alpha1.GuestActivation_GUEST_ACTIVATION_OBSERVED
)

func wantActivation(t *testing.T, call string, got map[string]machinev1alpha1.GuestActivation, grant string, want machinev1alpha1.GuestActivation) {
	t.Helper()
	expected := map[string]machinev1alpha1.GuestActivation{}
	if want != 0 {
		expected[grant] = want
	}
	if !maps.Equal(got, expected) {
		t.Errorf("%s activation = %v, want %v", call, got, expected)
	}
}

func (v *activationVM) wantDisk(grant string, want machinev1alpha1.GuestActivation) {
	v.t.Helper()
	list, err := v.s.ListMachines(v.t.Context(), &machinev1alpha1.ListMachinesRequest{})
	if err != nil || len(list.GetMachines()) != 1 {
		v.t.Fatalf("ListMachines = %v, %v", list, err)
	}
	for call, m := range map[string]*machinev1alpha1.Machine{"get": v.get(), "list": list.GetMachines()[0]} {
		wantActivation(v.t, call, m.GetVolumeActivation(), grant, want)
	}
}

func TestActivationWaitsFromSuccess(t *testing.T) {
	v := activeGuest(t)
	var now atomic.Int64
	now.Store(int64(time.Minute))
	clock := func() time.Duration { return time.Duration(now.Load()) }
	v.s.activationNow = clock
	// A slow call must not use up the guest's grace.
	v.mu.Lock()
	v.onAdd = func(string) { now.Add(int64(time.Minute)) }
	v.mu.Unlock()
	vol := v.disk("grant-1")
	v.wantDisk("grant-1", 0)
	now.Add(int64(29 * time.Second))
	v.attach(vol)
	v.restart()
	v.s.activationNow = clock
	v.wantDisk("grant-1", 0)
	now.Add(int64(time.Second))
	v.wantDisk("grant-1", silent)
	v.event("virtio-device", "activated", "vol-another")
	v.wantDisk("grant-1", silent)
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("grant-1", activated)
}

func (v *activationVM) disk(id string) *machinev1alpha1.Volume {
	v.t.Helper()
	data := fileDisk(v.t, "data", 1<<20)
	data.AttachmentId = id
	v.attach(data)
	return data
}

func (v *activationVM) attach(data *machinev1alpha1.Volume) {
	v.t.Helper()
	if _, err := v.s.AttachVolume(v.t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: v.ref, Volume: data, Order: order()}); err != nil {
		v.t.Fatal(err)
	}
}

func (v *activationVM) event(source, name, id string) {
	f, err := os.OpenFile(filepath.Join(v.store.Dir(standingID), eventsFile), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		v.t.Error(err)
		return
	}
	defer func() { _ = f.Close() }()
	_, err = fmt.Fprintf(f, `{"timestamp":{"secs":3,"nanos":0},"source":%q,"event":%q,"properties":{"id":%q}}`+"\n", source, name, id)
	if err != nil {
		v.t.Error(err)
	}
}

func (v *activationVM) get() *machinev1alpha1.Machine {
	v.t.Helper()
	got, err := v.s.GetMachine(v.t.Context(), &machinev1alpha1.GetMachineRequest{Id: standingID})
	if err != nil {
		v.t.Fatal(err)
	}
	return got.GetMachine()
}

func TestActivationBeforeAddReturns(t *testing.T) {
	v := activeGuest(t)
	v.mu.Lock()
	v.onAdd = func(id string) { v.event("virtio-device", "activated", id) }
	v.mu.Unlock()
	v.disk("grant-1")
	v.wantDisk("grant-1", activated)
}

func (v *activationVM) record(f func(*vmstate.Record)) {
	v.t.Helper()
	rec := v.rec()
	f(rec)
	if err := v.store.Save(rec); err != nil {
		v.t.Fatal(err)
	}
}

func (v *activationVM) modify(f func(*chapi.VmInfo)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f(&v.info)
}

func TestActivationBelongsToTheRunningGuest(t *testing.T) {
	for name, change := range map[string]func(*vmstate.Record){
		"stopping":      func(r *vmstate.Record) { r.StopDeadline = time.Now() },
		"not booted":    func(r *vmstate.Record) { r.Booted = false },
		"different VMM": func(r *vmstate.Record) { r.VMM = "other" },
		"legacy":        func(r *vmstate.Record) { r.DriverWatches = nil },
		"transferring":  func(r *vmstate.Record) { r.Migration = &vmstate.Migration{Phase: phaseRunning} },
		"unplugging":    func(r *vmstate.Record) { r.Detaching = []string{"vol-data"} },
		"uncertain add": func(r *vmstate.Record) { r.Attaching = map[string]string{"vol-data": "grant-1"} },
	} {
		t.Run(name, func(t *testing.T) {
			v := activeGuest(t)
			v.disk("grant-1")
			v.event("virtio-device", "activated", "vol-data")
			v.wantDisk("grant-1", activated)
			v.record(change)
			v.wantDisk("grant-1", 0)
		})
	}
}

func TestActivationNeedsTheSameDisk(t *testing.T) {
	for name, change := range map[string]func(*chapi.VmInfo){
		"not present":  func(i *chapi.VmInfo) { i.Config.Disks = nil },
		"paused":       func(i *chapi.VmInfo) { i.State = chapi.StatePaused },
		"another path": func(i *chapi.VmInfo) { i.Config.Disks[0].Path = "/another" },
		"ambiguous":    func(i *chapi.VmInfo) { i.Config.Disks = append(i.Config.Disks, i.Config.Disks[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			v := activeGuest(t)
			v.disk("grant-1")
			v.event("virtio-device", "activated", "vol-data")
			v.modify(change)
			v.wantDisk("grant-1", 0)
		})
	}
}

func TestActivationNeedsUniqueAttachments(t *testing.T) {
	v := activeGuest(t)
	v.disk("grant-1")
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("grant-1", activated)
	other := fileDisk(t, "second", 1<<20)
	other.AttachmentId = "grant-1"
	v.attach(other)
	v.wantDisk("grant-1", 0)
}

func (v *activationVM) detach(grant string) {
	v.t.Helper()
	_, err := v.s.DetachVolume(v.t.Context(), &machinev1alpha1.DetachVolumeRequest{Ref: v.ref, Name: "data", AttachmentId: grant, Order: order()})
	if err != nil {
		v.t.Fatal(err)
	}
}

func TestActivationWaitsForTheOldSlot(t *testing.T) {
	t.Run("removal reached the log", func(t *testing.T) {
		v := activeGuest(t)
		v.disk("old")
		v.detach("old")
		v.event("virtio-device", "activated", "vol-data")
		v.event("vm", "device-removed", "vol-data")
		v.restart()
		v.disk("new")
		v.wantDisk("new", 0)
		v.event("virtio-device", "activated", "vol-data")
		v.wantDisk("new", activated)
	})
	t.Run("removals still queued", func(t *testing.T) {
		v := activeGuest(t)
		v.disk("old")
		// Devices from boot and earlier runtimes have no watch.
		v.record(func(r *vmstate.Record) { r.DriverWatches = nil })
		v.detach("old")
		v.restart()
		v.disk("second")
		// An activation from the first guest-visible disk can still arrive.
		v.event("virtio-device", "activated", "vol-data")
		v.wantDisk("second", 0)
		v.detach("second")
		// This event can belong to the first removal. It cannot prove the second.
		v.event("vm", "device-removed", "vol-data")
		v.disk("third")
		v.event("virtio-device", "activated", "vol-data")
		v.wantDisk("third", 0)
	})
}

func TestActivationBootStartsAfresh(t *testing.T) {
	v := activeGuest(t)
	v.disk("old")
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("old", activated)
	v.modify(func(i *chapi.VmInfo) { i.State = chapi.StateCreated })
	_, err := v.s.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: v.ref, Power: machinev1alpha1.Power_POWER_ON})
	if err != nil {
		t.Fatal(err)
	}
	v.wantDisk("old", 0)
}

func TestActivationWithoutRemovalPosition(t *testing.T) {
	v := activeGuest(t)
	v.disk("old")
	v.modify(func(i *chapi.VmInfo) { i.Config.Disks = nil })
	// e.g. the runtime restarts after a previous version sends the removal.
	v.record(func(r *vmstate.Record) { r.Detaching = []string{"vol-data"}; r.DriverWatches = nil })
	v.detach("old")
	v.disk("new")
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("new", 0)
}

// The runtime stops with the tap already in the VMM but still Attaching
// in the record. A repeat completes the attach without opening another tap.
func TestActivationAfterInterruptedInterfaceAdd(t *testing.T) {
	v := activeGuest(t)
	now := time.Minute
	v.s.activationNow = func() time.Duration { return now }
	v.disk("shared-id")
	nic := tapInterface("data")
	nic.AttachmentId = "shared-id"
	n, _ := netConfig(nic)
	v.record(func(r *vmstate.Record) {
		r.Attaching = map[string]string{n.ID: nic.GetAttachmentId()}
		v.s.watchAdd(r, &chapi.VmInfo{State: chapi.StateRunning}, n.ID, nic.GetAttachmentId(), true)
	})
	v.modify(func(i *chapi.VmInfo) { i.Config.Net = append(i.Config.Net, n) })
	v.restart()
	now += time.Minute
	v.s.activationNow = func() time.Duration { return now }
	v.event("virtio-device", "activated", "vol-data")
	attach := func() {
		t.Helper()
		if _, err := v.s.AttachInterface(t.Context(), &machinev1alpha1.AttachInterfaceRequest{Ref: v.ref, Interface: nic}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want machinev1alpha1.GuestActivation) {
		t.Helper()
		wantActivation(t, "interface", v.get().GetInterfaceActivation(), "shared-id", want)
		v.wantDisk("shared-id", activated)
	}
	attach()
	check(0)
	now += 30 * time.Second
	attach()
	check(silent)
	v.event("virtio-device", "activated", "if-data")
	check(activated)
	v.modify(func(i *chapi.VmInfo) { i.Config.Net[0].Mac = "52:54:00:98:76:54" })
	check(0)
}

func TestActivationNeedsASupportedLiveAdd(t *testing.T) {
	for _, name := range []string{"cold", "unidentified", "vhost", "unknown VMM"} {
		t.Run(name, func(t *testing.T) {
			v := activeGuest(t)
			switch name {
			case "cold":
				v.modify(func(i *chapi.VmInfo) { i.State = chapi.StateCreated })
				v.disk("first")
				v.modify(func(i *chapi.VmInfo) { i.State = chapi.StateRunning })
			case "unidentified":
				v.disk("")
			case "vhost":
				disk := vhostVolume("data", filepath.Join(v.store.Dir(standingID), "vhost.sock"), 0)
				disk.AttachmentId = "first"
				v.attach(disk)
			case "unknown VMM":
				v.record(func(r *vmstate.Record) { r.VMM = "other" })
				v.disk("first")
				v.record(func(r *vmstate.Record) { r.VMM = PinnedVMM })
			}
			v.event("virtio-device", "activated", "vol-data")
			v.wantDisk("first", 0)
		})
	}
}

func TestActivationLostAnswer(t *testing.T) {
	v := activeGuest(t)
	v.mu.Lock()
	v.onAdd = func(id string) {
		v.event("virtio-device", "activated", id)
		v.lostAnswer = true
	}
	v.mu.Unlock()
	disk := fileDisk(t, "data", 1<<20)
	disk.AttachmentId = "first"
	if _, err := v.s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: v.ref, Volume: disk, Order: order()}); err == nil {
		t.Fatal("attach succeeded without an answer or a read back")
	}
	v.wantDisk("first", 0)
	v.restart()
	v.attach(disk)
	v.wantDisk("first", activated)
}

func TestActivationEvidenceIsOptional(t *testing.T) {
	unobserved := func(v *activationVM) {
		v.t.Helper()
		v.event("virtio-device", "activated", "vol-data")
		v.wantDisk("first", 0)
		v.detach("first")
	}
	t.Run("missing at add", func(t *testing.T) {
		v := activeGuest(t)
		path := filepath.Join(v.store.Dir(standingID), eventsFile)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		v.disk("first")
		writeEvents(t, path, "booted")
		unobserved(v)
	})
	t.Run("partial on get", func(t *testing.T) {
		v := activeGuest(t)
		v.disk("first")
		if err := os.WriteFile(filepath.Join(v.store.Dir(standingID), eventsFile), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		unobserved(v)
	})
	t.Run("too many removals", func(t *testing.T) {
		v := activeGuest(t)
		v.record(func(r *vmstate.Record) {
			r.DriverWatches = map[string]vmstate.DriverWatch{}
			for i := range 2 * maxDevices {
				r.DriverWatches[fmt.Sprintf("vol-%d", i)] = vmstate.DriverWatch{}
			}
		})
		v.disk("first")
		unobserved(v)
	})
	t.Run("inherited", func(t *testing.T) {
		v := activeGuest(t)
		v.disk("first")
		v.record(func(r *vmstate.Record) {
			r.Receive = &vmstate.Receive{State: vmstate.Promoted, AttemptID: "move"}
			v.s.beginDriverHistory(r)
		})
		unobserved(v)
		v.event("vm", "device-removed", "vol-data")
		v.disk("later")
		v.event("virtio-device", "activated", "vol-data")
		v.wantDisk("later", activated)
	})
}

func TestActivationCompletedLegacyDetach(t *testing.T) {
	v := activeGuest(t)
	v.disk("old")
	v.detach("old")
	// A previous runtime finishes the detach. Its record carries no
	// information about the slot or the events it can still produce.
	v.record(func(r *vmstate.Record) {
		*r = vmstate.Record{Version: r.Version, Ref: r.Ref, Spec: r.Spec, Mode: r.Mode, Created: true, Booted: true, VMM: PinnedVMM, VolumeOrder: r.VolumeOrder}
	})
	v.restart()
	v.disk("new")
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("new", 0)
}

func TestActivationRequiresContinuousHistory(t *testing.T) {
	for _, step := range []string{"after observing", "after the next add", "before the next add", "before a save and restart"} {
		t.Run(step, func(t *testing.T) {
			v := activeGuest(t)
			now := time.Minute
			clock := func() time.Duration { return now }
			v.s.activationNow = clock
			path := filepath.Join(v.store.Dir(standingID), eventsFile)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			v.disk("first")
			v.event("virtio-device", "activated", "vol-data")
			v.wantDisk("first", activated)
			add := func() {
				d := fileDisk(t, "second", 1<<20)
				d.AttachmentId = "next"
				v.attach(d)
			}
			switch step {
			case "after observing":
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			case "before a save and restart":
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
				add()
				v.restart()
				v.s.activationNow = clock
			case "after the next add":
				add()
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
				v.restart()
				v.s.activationNow = clock
			case "before the next add":
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
				add()
			}
			now += time.Minute
			v.wantDisk("", 0)
		})
	}
}

func TestActivationWithManyDisks(t *testing.T) {
	v := activeGuest(t)
	now := time.Minute
	v.s.activationNow = func() time.Duration { return now }
	for i := range 28 {
		disk := fileDisk(t, fmt.Sprintf("disk%d", i), 1<<20)
		disk.AttachmentId = fmt.Sprintf("grant%d", i)
		v.attach(disk)
		v.event("virtio-device", "activated", volumeID(disk.GetName()))
	}
	now += time.Minute
	got := v.get().GetVolumeActivation()
	for i := range 28 {
		if got[fmt.Sprintf("grant%d", i)] != activated {
			t.Fatalf("disk %d of 28 missing from %v", i, got)
		}
	}
	v.record(func(r *vmstate.Record) { r.Migration = &vmstate.Migration{Phase: phaseRunning} })
	v.wantDisk("", 0)
}

func TestActivationBeforeTheNewBootReachesTheLog(t *testing.T) {
	v := activeGuest(t)
	v.disk("old")
	v.detach("old")
	v.modify(func(i *chapi.VmInfo) { i.State = chapi.StateCreated })
	if _, err := v.s.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: v.ref, Power: machinev1alpha1.Power_POWER_ON}); err != nil {
		t.Fatal(err)
	}
	v.disk("new")
	// The last activation of the old boot is still ahead of the old
	// removal and the new boot in the queue.
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("new", 0)
	v.event("vm", "device-removed", "vol-data")
	v.event("vm", "booted", "")
	v.wantDisk("new", 0)
	// A later hot plug can be watched after the boundary is visible.
	disk := fileDisk(t, "later", 1<<20)
	disk.AttachmentId = "later"
	v.attach(disk)
	v.event("virtio-device", "activated", "vol-later")
	v.wantDisk("later", activated)
}

func TestActivationRetryPreservesTheLastRead(t *testing.T) {
	v := activeGuest(t)
	now := time.Minute
	clock := func() time.Duration { return now }
	v.s.activationNow = clock
	path := filepath.Join(v.store.Dir(standingID), eventsFile)
	prior, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v.disk("first")
	v.mu.Lock()
	v.onAdd = func(string) { v.lostAnswer = true }
	v.mu.Unlock()
	second := dataDisk(t, "second")
	if _, err := v.s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: v.ref, Volume: second, Order: order()}); err == nil {
		t.Fatal("the answer should be lost")
	}
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("first", activated)
	// B is already present. The retry only records it, so there is no
	// second add or monitor read to refresh the checkpoint.
	v.attach(second)
	if err := os.WriteFile(path, prior, 0600); err != nil {
		t.Fatal(err)
	}
	v.restart()
	now += time.Minute
	v.s.activationNow = clock
	v.wantDisk("", 0)
}

func TestActivationRepeatedPromotionChecksHistory(t *testing.T) {
	v := activeGuest(t)
	v.record(func(r *vmstate.Record) {
		r.Receive = &vmstate.Receive{State: vmstate.Promoted, AttemptID: "move"}
		v.s.beginDriverHistory(r)
	})
	now := time.Minute
	v.s.activationNow = func() time.Duration { return now }
	path := filepath.Join(v.store.Dir(standingID), eventsFile)
	prior, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v.disk("first")
	v.event("virtio-device", "activated", "vol-data")
	v.wantDisk("first", activated)
	if err := os.WriteFile(path, prior, 0600); err != nil {
		t.Fatal(err)
	}
	now += time.Minute
	got, err := v.s.Promote(t.Context(), &machinev1alpha1.PromoteRequest{Ref: v.ref, AttemptId: "move"})
	if err != nil {
		t.Fatal(err)
	}
	wantActivation(t, "promote", got.GetMachine().GetVolumeActivation(), "", 0)
	v.wantDisk("", 0)
}
