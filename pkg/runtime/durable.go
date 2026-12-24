// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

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

// sysClassBlock and sysDevBlock list the host's block devices by kernel name
// and by number.
var sysClassBlock, sysDevBlock = "/sys/class/block", "/sys/dev/block"

// blockDevice is the kernel's name of the block device path, as the VMM sees
// it, and whether it is known to be one. The runtime may not see the host's /dev (the chart's pod): then
// the host's sysfs, which it does see, has to know a device of the name udev
// gives it, /dev/<kernel name> or /dev/mapper/<device-mapper name>. Unlike
// direct, it takes nothing it cannot see for one.
func blockDevice(path string) (string, bool) {
	fi, err := os.Stat(path)
	if err == nil {
		if fi.Mode()&os.ModeDevice == 0 || fi.Mode()&os.ModeCharDevice != 0 {
			return "", false
		}
		dev := fi.Sys().(*syscall.Stat_t).Rdev
		link, err := os.Readlink(filepath.Join(sysDevBlock, fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev))))
		if err != nil {
			return "", true
		}
		return filepath.Base(link), true
	}
	name, ok := strings.CutPrefix(filepath.Clean(path), "/dev/")
	if !ok || !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if mapped, ok := strings.CutPrefix(name, "mapper/"); ok {
		names, _ := filepath.Glob(filepath.Join(sysClassBlock, "dm-*", "dm", "name"))
		for _, n := range names {
			if data, err := os.ReadFile(n); err == nil && strings.TrimSuffix(string(data), "\n") == mapped {
				return filepath.Base(filepath.Dir(filepath.Dir(n))), true
			}
		}
		return "", false
	}
	if strings.Contains(name, "/") {
		return "", false
	}
	if _, err = os.Stat(filepath.Join(sysClassBlock, name)); err != nil {
		return "", false
	}
	return name, true
}

// staleRequests is an error, which names the disk, while the block device of a
// volume that is about to be opened for a guest has requests outstanding. They
// are from before: a request outlives the VMM that made it and was killed, and
// is carried out once the disk's backend answers again. A guest that ran by
// then would have its own, later write overwritten. Somebody else's request
// (udev probes disks) only delays the guest. Of a file, or a device this
// runtime cannot see, nothing is known.
func staleRequests(vols ...*machinev1alpha1.Volume) error {
	for _, v := range vols {
		path := v.GetDevice().GetBlockPath()
		if path == "" {
			continue
		}
		dev, _ := blockDevice(path)
		if dev == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(sysClassBlock, dev, "inflight"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var reads, writes int
		if err == nil {
			_, err = fmt.Sscan(string(data), &reads, &writes)
		}
		if err != nil {
			return fmt.Errorf("reading the outstanding requests of disk %s (%s): %w", v.GetName(), path, err)
		}
		if reads+writes > 0 {
			return fmt.Errorf("disk %s (%s) has %d requests outstanding from before, which its storage has not answered; they may still write", v.GetName(), path, reads+writes)
		}
	}
	return nil
}

// openedAs is how the VMM opens volume v as its disk d.
func openedAs(v *machinev1alpha1.Volume, d *chapi.DiskConfig) vmstate.Disk {
	path := v.GetDevice().GetBlockPath()
	_, isDevice := blockDevice(path)
	return vmstate.Disk{
		Direct:      d != nil && d.Direct && !d.VhostUser,
		BlockDevice: path != "" && isDevice,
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
