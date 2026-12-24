// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// Machine.durable_writes: the guest is told that a write is done only once
// the volume's backend has it. It holds for a disk its VMM opened O_DIRECT on
// a block device: cloud-hypervisor completes a write when the kernel does,
// and past the page cache the kernel does when the device did. It does not
// hold through the page cache, nor for a file, whose file system stands
// between, nor for a vhost-user-blk backend, which this runtime knows nothing
// of.
//
// It is a fact of the running machine, not of its spec: it is read from the
// VMM's own configuration and recorded before the disk is opened, at the
// boot, a hot-plug, or a target's promotion (vmstate.Record.Disks), and
// reported from there, also once the VMM is gone: that is when it is asked
// for. It is tested for PinnedVMM only (test/durablewrites), and false for
// any other.

// sysClassBlock lists the host's block devices by kernel name.
var sysClassBlock = "/sys/class/block"

// isBlockDevice reports whether path is known to be a block device, as the
// VMM sees it. The runtime may not see the host's /dev (the chart's pod): then
// the host's sysfs, which it does see, has to know a device of the name udev
// gives it, /dev/<kernel name> or /dev/mapper/<device-mapper name>. Unlike
// direct, it takes nothing it cannot see for one.
func isBlockDevice(path string) bool {
	fi, err := os.Stat(path)
	if err == nil {
		return fi.Mode()&os.ModeDevice != 0 && fi.Mode()&os.ModeCharDevice == 0
	}
	name, ok := strings.CutPrefix(filepath.Clean(path), "/dev/")
	if !ok || !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if mapped, ok := strings.CutPrefix(name, "mapper/"); ok {
		names, _ := filepath.Glob(filepath.Join(sysClassBlock, "dm-*", "dm", "name"))
		for _, n := range names {
			if data, err := os.ReadFile(n); err == nil && strings.TrimSuffix(string(data), "\n") == mapped {
				return true
			}
		}
		return false
	}
	if strings.Contains(name, "/") {
		return false
	}
	_, err = os.Stat(filepath.Join(sysClassBlock, name))
	return err == nil
}

// openedAs is how the VMM opens volume v as its disk d.
func openedAs(v *machinev1alpha1.Volume, d *chapi.DiskConfig) vmstate.Disk {
	path := v.GetDevice().GetBlockPath()
	return vmstate.Disk{
		Direct:      d != nil && d.Direct && !d.VhostUser,
		BlockDevice: path != "" && isBlockDevice(path),
	}
}

// noteDisks records in rec, which the caller saves before the VMM opens (or
// a promoted guest uses) the disks, how the VMM's configuration info opens
// spec's volumes, and which VMM it is.
func (s *Server) noteDisks(ctx context.Context, c *chapi.Client, rec *vmstate.Record, spec *machinev1alpha1.MachineSpec, info *chapi.VmInfo) error {
	ping, err := c.Ping(ctx)
	if err != nil {
		return err
	}
	rec.VMM = "cloud-hypervisor v" + ping.Version
	rec.Disks = map[string]vmstate.Disk{}
	for _, v := range spec.GetVolumes() {
		id := volumeID(v.GetName())
		rec.Disks[id] = openedAs(v, info.Disk(id))
	}
	return nil
}

// durableWrites is rec's Machine.durable_writes. A disk that is recorded and
// not in spec (its hot-plug is not finished) counts too, and one in spec that
// is not recorded (an earlier version of this runtime opened it) is not
// known.
func durableWrites(rec *vmstate.Record, spec *machinev1alpha1.MachineSpec) bool {
	if rec.VMM != PinnedVMM {
		return false
	}
	readOnly := map[string]bool{}
	for _, v := range spec.GetVolumes() {
		id := volumeID(v.GetName())
		if v.GetReadOnly() {
			readOnly[id] = true
		} else if _, ok := rec.Disks[id]; !ok {
			return false
		}
	}
	for id, d := range rec.Disks {
		if !readOnly[id] && (!d.Direct || !d.BlockDevice) {
			return false
		}
	}
	return true
}
