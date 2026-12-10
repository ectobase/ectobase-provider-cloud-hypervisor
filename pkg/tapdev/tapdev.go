// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package tapdev opens a tap device's queues. The provider hands the
// descriptors to cloud-hypervisor rather than the tap's name: a migration
// target passes its own tap's descriptors to vm.receive-migration, whatever
// the tap is called on that host.
package tapdev

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Open opens queues descriptors of the tap device name, with the flags
// cloud-hypervisor uses: IFF_TAP|IFF_NO_PI|IFF_VNET_HDR, and
// IFF_MULTI_QUEUE when queues > 1. Opening a tap that does not exist
// creates it (CAP_NET_ADMIN), for as long as a descriptor is open; opening
// an existing tap needs CAP_NET_ADMIN or the tap's owner or group.
func Open(name string, queues int) ([]*os.File, error) {
	if queues < 1 {
		return nil, fmt.Errorf("tap %s: %d queues", name, queues)
	}
	flags := uint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	if queues > 1 {
		flags |= unix.IFF_MULTI_QUEUE
	}
	var files []*os.File
	for range queues {
		fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			Close(files)
			return nil, fmt.Errorf("tap %s: /dev/net/tun: %w", name, err)
		}
		ifr, err := unix.NewIfreq(name)
		if err != nil {
			_ = unix.Close(fd)
			Close(files)
			return nil, fmt.Errorf("tap %s: %w", name, err)
		}
		ifr.SetUint16(flags)
		if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
			_ = unix.Close(fd)
			Close(files)
			return nil, fmt.Errorf("tap %s: TUNSETIFF: %w", name, err)
		}
		files = append(files, os.NewFile(uintptr(fd), "tap:"+name))
	}
	return files, nil
}

// Close closes files.
func Close(files []*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

// Fds returns the descriptors of files.
func Fds(files []*os.File) []int {
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd())
	}
	return fds
}
