// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"os"
	"path/filepath"
	"testing"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// TestBlockDevice: only what is known to be a block device is one, also
// where the runtime sees the host's sysfs and not its /dev.
func TestBlockDevice(t *testing.T) {
	old := sysClassBlock
	sysClassBlock = t.TempDir()
	t.Cleanup(func() { sysClassBlock = old })
	for _, d := range []string{"ectobasetest0", "dm-7/dm"} {
		if err := os.MkdirAll(filepath.Join(sysClassBlock, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sysClassBlock, "dm-7/dm/name"), []byte("ectobase-luks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "disk.raw")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/dev/ectobasetest0":        "ectobasetest0",
		"/dev/ectobasetest1":        "",
		"/dev/mapper/ectobase-luks": "dm-7",
		"/dev/mapper/ectobase-none": "",
		"/dev/disk/by-id/ectobase":  "",
		"/dev/null":                 "", // a character device
		file:                        "",
		file + "-gone":              "",
	} {
		if got, ok := blockDevice(path); got != want || ok != (want != "") {
			t.Errorf("blockDevice(%s) = %q, %v, want %q", path, got, ok, want)
		}
	}
}

// TestDurableWrites: true only when every writable disk, as recorded when it
// was opened, is a block device opened O_DIRECT by the tested VMM.
func TestDurableWrites(t *testing.T) {
	good := vmstate.Disk{Direct: true, BlockDevice: true}
	ro := func(v *machinev1alpha1.Volume) *machinev1alpha1.Volume { v.ReadOnly = true; return v }
	boot, data := blockVolume("boot", "/dev/rbd0"), blockVolume("data", "/dev/rbd1")
	disks := func(b, d vmstate.Disk) map[string]vmstate.Disk {
		return map[string]vmstate.Disk{volumeID("boot"): b, volumeID("data"): d}
	}
	for _, tt := range []struct {
		name  string
		vmm   string
		vols  []*machinev1alpha1.Volume
		disks map[string]vmstate.Disk
		want  bool
	}{
		{"both", PinnedVMM, []*machinev1alpha1.Volume{boot, data}, disks(good, good), true},
		{"no disk", PinnedVMM, nil, nil, true},
		{"another VMM", "cloud-hypervisor v55.1.0", []*machinev1alpha1.Volume{boot, data}, disks(good, good), false},
		{"an earlier version's record", "", []*machinev1alpha1.Volume{boot}, nil, false},
		{"a disk that is not recorded", PinnedVMM, []*machinev1alpha1.Volume{boot, data}, map[string]vmstate.Disk{volumeID("boot"): good}, false},
		{"through the page cache", PinnedVMM, []*machinev1alpha1.Volume{boot, data}, disks(good, vmstate.Disk{BlockDevice: true}), false},
		{"a file", PinnedVMM, []*machinev1alpha1.Volume{boot, data}, disks(good, vmstate.Disk{Direct: true}), false},
		{"a read-only disk through the page cache", PinnedVMM, []*machinev1alpha1.Volume{boot, ro(blockVolume("data", "/dev/rbd1"))}, disks(good, vmstate.Disk{}), true},
		{"a hot-plug that is not in the spec yet", PinnedVMM, []*machinev1alpha1.Volume{boot}, disks(good, vmstate.Disk{BlockDevice: true}), false},
	} {
		if got := durableWrites(&vmstate.Record{VMM: tt.vmm, Disks: tt.disks}, &machinev1alpha1.MachineSpec{Volumes: tt.vols}); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestOpenedAs: what is recorded comes from the VMM's configuration; a
// vhost-user-blk backend is never durable.
func TestOpenedAs(t *testing.T) {
	v := blockVolume("data", "/dev/ectobase-none")
	if d := openedAs(v, &chapi.DiskConfig{Direct: true}); !d.Direct || d.BlockDevice {
		t.Errorf("a path that is not there: %+v", d)
	}
	if d := openedAs(v, nil); d.Direct {
		t.Errorf("a disk the VMM does not have: %+v", d)
	}
	vhost := &machinev1alpha1.Volume{Name: "data", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_VhostUserBlkSocket{VhostUserBlkSocket: "/run/x.sock"}}}
	if d := openedAs(vhost, &chapi.DiskConfig{Direct: true, VhostUser: true}); d.Direct || d.BlockDevice {
		t.Errorf("vhost-user-blk: %+v", d)
	}
}
