// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package guestcpu

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The calls of linux/kvm.h that need no VM.
const (
	kvmGetMSRIndexList        = 0xc004ae02
	kvmCheckExtension         = 0xae03
	kvmGetSupportedCPUID      = 0xc008ae05
	kvmGetMSRFeatureIndexList = 0xc004ae0a
	kvmGetMSRs                = 0xc008ae88
)

// device is KVM behind its device.
type device struct{ dev *os.File }

func openKVM(path string) (*device, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return &device{f}, nil
}

func (d *device) call(request uintptr, arg unsafe.Pointer) (int, error) {
	for {
		n, _, errno := unix.Syscall(unix.SYS_IOCTL, d.dev.Fd(), request, uintptr(arg))
		switch errno {
		case 0:
			return int(n), nil
		case unix.EINTR:
		default:
			return 0, errno
		}
	}
}

// SupportedCPUID implements KVM.
func (d *device) SupportedCPUID() ([]Leaf, error) {
	const most = 1024
	// struct kvm_cpuid2, with entries of struct kvm_cpuid_entry2.
	type entry struct {
		function, index, flags, eax, ebx, ecx, edx uint32
		_                                          [3]uint32
	}
	in := struct {
		n, _    uint32
		entries [most]entry
	}{n: most}
	if _, err := d.call(kvmGetSupportedCPUID, unsafe.Pointer(&in)); err != nil {
		return nil, err
	}
	var out []Leaf
	for _, e := range in.entries[:min(in.n, most)] {
		out = append(out, Leaf{e.function, e.index, e.eax, e.ebx, e.ecx, e.edx})
	}
	if len(out) == 0 {
		return nil, errors.New("KVM names none")
	}
	return out, nil
}

// SavedMSRs implements KVM.
func (d *device) SavedMSRs() ([]uint32, error) { return d.list(kvmGetMSRIndexList) }

// FeatureMSRs implements KVM.
func (d *device) FeatureMSRs() ([]uint32, error) { return d.list(kvmGetMSRFeatureIndexList) }

func (d *device) list(request uintptr) ([]uint32, error) {
	const most = 4096
	in := struct { // struct kvm_msr_list
		n       uint32
		indexes [most]uint32
	}{n: most}
	if _, err := d.call(request, unsafe.Pointer(&in)); err != nil {
		return nil, err
	}
	if in.n == 0 {
		return nil, errors.New("KVM names none")
	}
	return in.indexes[:min(in.n, most)], nil
}

// FeatureMSR implements KVM.
func (d *device) FeatureMSR(index uint32) (uint64, error) {
	in := struct { // struct kvm_msrs, with one struct kvm_msr_entry
		n, _     uint32
		index, _ uint32
		data     uint64
	}{n: 1, index: index}
	switch n, err := d.call(kvmGetMSRs, unsafe.Pointer(&in)); {
	case err != nil:
		return 0, err
	case n != 1:
		return 0, fmt.Errorf("KVM does not tell register %#x", index)
	}
	return in.data, nil
}

// Extension implements KVM.
func (d *device) Extension(capability uintptr) (int, error) {
	n, _, errno := unix.Syscall(unix.SYS_IOCTL, d.dev.Fd(), kvmCheckExtension, capability)
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}
