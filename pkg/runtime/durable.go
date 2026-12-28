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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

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

// staleRequests is an error, which names the disk, unless the block device of
// every volume that is about to be opened for a guest is known to have no request
// outstanding. They would be from before: a request outlives the VMM that made it
// and was killed, and is carried out once the disk's backend answers again. A
// guest that ran by then would have its own, later write overwritten. Somebody
// else's request (udev probes disks) only delays the guest. Of a file, or a
// device this runtime cannot see, nothing is known.
func staleRequests(vols ...*machinev1alpha1.Volume) error {
	for _, v := range vols {
		path := v.GetDevice().GetBlockPath()
		if path == "" {
			continue
		}
		dev, isDevice := blockDevice(path)
		if !isDevice {
			continue
		}
		n, err := outstanding(dev)
		if err != nil {
			return fmt.Errorf("whether disk %s (%s) has requests outstanding from before is not known: %w", v.GetName(), path, err)
		}
		if n > 0 {
			return fmt.Errorf("disk %s (%s) has %d requests outstanding from before, which its storage has not answered; they may still write", v.GetName(), path, n)
		}
	}
	return nil
}

// outstanding is the number of requests block device dev was given and has not
// answered: the ninth number of its stat. Its inflight would leave out those its
// driver has not begun. The kernel counts none that came while queue/iostats was
// 0. A request-based device (krbd) waits for them all before it takes a 1 there,
// a device-mapper one does not; so the devices below are asked too, as long as
// dev is all that uses them: on a disk that others use there is always some
// request.
func outstanding(dev string) (int, error) {
	if dev == "" {
		return 0, errors.New("sysfs does not know the device")
	}
	dir := filepath.Join(sysClassBlock, dev)
	data, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(data))
	if len(f) < 9 {
		return 0, fmt.Errorf("%s/stat is %q", dir, data)
	}
	if n, err := strconv.Atoi(f[8]); n != 0 || err != nil {
		return n, err
	}
	// Only now: this read may block (readSetting).
	setting := dir + "/queue/iostats"
	on, err := readSetting(setting)
	if errors.Is(err, fs.ErrNotExist) { // a partition: its disk's
		setting = dir + "/../queue/iostats"
		on, err = readSetting(setting)
	}
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(string(on)) != "1" {
		return 0, fmt.Errorf("the kernel counts none while %s is 0; once the storage answers again, set it to 1", setting)
	}
	below, err := os.ReadDir(dir + "/slaves")
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // a partition has none
		return 0, err
	}
	for _, b := range below {
		users, err := os.ReadDir(filepath.Join(sysClassBlock, b.Name(), "holders"))
		if err != nil {
			return 0, err
		}
		if len(users) > 1 {
			continue
		}
		if n, err := outstanding(b.Name()); n != 0 || err != nil {
			return n, err
		}
	}
	return 0, nil
}

// settingTimeout bounds the wait for a read of a queue's setting.
var settingTimeout = time.Second

// settingReads are the reads of queue settings under way, by path.
var settingReads = struct {
	sync.Mutex
	m map[string]*settingRead
}{m: map[string]*settingRead{}}

type settingRead struct {
	begun time.Time
	done  chan struct{}
	data  []byte
	err   error
}

// readSetting reads a queue's setting. While a write to one waits for the
// device's outstanding requests, and so for its storage, the kernel lets nobody
// read them (limits_lock), and nothing ends such a read: its thread stays in the
// kernel, and keeps this process from exiting. So there is one read of a file at
// a time, and one that is not done within settingTimeout is not waited for, by
// later callers not at all.
//
// A caller that is about to take a machine's lock asks staleRequests before too:
// the wait is over by then, and is not one for whoever needs the lock.
func readSetting(path string) ([]byte, error) {
	settingReads.Lock()
	r := settingReads.m[path]
	if r == nil {
		r = &settingRead{begun: time.Now(), done: make(chan struct{})}
		settingReads.m[path] = r
		go func() {
			r.data, r.err = os.ReadFile(path)
			settingReads.Lock()
			delete(settingReads.m, path)
			settingReads.Unlock()
			close(r.done)
		}()
	}
	settingReads.Unlock()
	select {
	case <-r.done:
		return r.data, r.err
	case <-time.After(time.Until(r.begun.Add(settingTimeout))):
		return nil, fmt.Errorf("%s cannot be read, as while a write to the queue's settings waits for the storage", path)
	}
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
	before := rec.Disks
	rec.Disks = map[string]vmstate.Disk{}
	for _, v := range spec.GetVolumes() {
		id := volumeID(v.GetName())
		rec.Disks[id] = openedAs(v, info.Disk(id))
	}
	// One whose plug was never recorded is opened with the others.
	for id, d := range before {
		if _, ok := rec.Attaching[id]; ok && info.Disk(id) != nil {
			rec.Disks[id] = d
		}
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
