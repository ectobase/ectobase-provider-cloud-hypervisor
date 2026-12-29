// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package guestcpu says what a guest gets of this host's CPU. A guest looks at its CPU when it
// boots and relies on that until it ends, so it may move live only to a host that gives it the
// same. That depends on the CPU, the kernel, its settings and the microcode. KVM has the last
// word on all of them, so it is asked, and no version is compared.
package guestcpu

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Part is one thing that has to be equal on both hosts of a live move, as text.
type Part struct{ Name, Value string }

// KVM is what is asked of /dev/kvm. It needs no VM and no root, only read and write on the device.
type KVM interface {
	// SupportedCPUID are the CPUID leaves that KVM can give a guest.
	SupportedCPUID() ([]Leaf, error)
	// SavedMSRs are the registers of a guest that KVM can save, and FeatureMSRs those that say
	// what the CPU and KVM can do.
	SavedMSRs() ([]uint32, error)
	FeatureMSRs() ([]uint32, error)
	// FeatureMSR is the value of one of FeatureMSRs.
	FeatureMSR(index uint32) (uint64, error)
	// Extension is KVM's answer about a capability (KVM_CAP_*), 0 if it does not have it.
	Extension(capability uintptr) (int, error)
}

// Leaf is an entry of CPUID.
type Leaf struct{ Function, Index, EAX, EBX, ECX, EDX uint32 }

// ErrNoClockScaling is of a host whose KVM cannot scale the clock of a guest. Its guests would
// not start again on a slower clock. A faster one KVM takes without a word, although it only
// imitates it then.
var ErrNoClockScaling = errors.New("KVM cannot scale a guest's clock (TSC) on this host, so a guest from a host with another clock rate would have a wrong one")

const (
	capTSCControl uintptr = 60  // KVM_CAP_TSC_CONTROL
	capXSAVE2     uintptr = 208 // KVM_CAP_XSAVE2
)

// featureMSRs tell the guest which flaws of the CPU it need not guard against, and what of the
// CPU it may use.
var featureMSRs = []struct {
	name  string
	index uint32
}{
	{"ARCH_CAPABILITIES", 0x10a},
	{"PERF_CAPABILITIES", 0x345},
	{"DE_CFG", 0xc0011029},
	{"PLATFORM_INFO", 0xce},
}

// ignoreMSRs is KVM's setting to ignore a guest's access to a register that it does not know.
// Without it the same access is an error in the guest.
const ignoreMSRs = "/sys/module/kvm/parameters/ignore_msrs"

// OfHost asks this host's KVM, and reads the rest. It returns what it has with an error too.
func OfHost() ([]Part, error) {
	k, err := openKVM("/dev/kvm")
	if err != nil {
		return nil, err
	}
	defer func() { _ = k.dev.Close() }()
	cpuinfo, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return nil, err
	}
	defer func() { _ = cpuinfo.Close() }()
	setting, err := os.ReadFile(ignoreMSRs)
	if err != nil {
		return nil, err
	}
	return Parts(k, cpuinfo, string(setting))
}

// Parts are what has to be equal, from KVM's answers, /proc/cpuinfo and the setting ignore_msrs.
// If one of them cannot be known, or the host is not fit for live moves, it is an error, with the
// parts that are known.
func Parts(k KVM, cpuinfo io.Reader, ignored string) ([]Part, error) {
	parts, err := cpuParts(cpuinfo)
	if err != nil {
		return parts, err
	}
	leaves, err := k.SupportedCPUID()
	if err != nil {
		return parts, fmt.Errorf("the CPU features that KVM offers: %w", err)
	}
	parts = append(parts, Part{"cpuid", features(leaves)})

	known, err := k.FeatureMSRs()
	if err != nil {
		return parts, fmt.Errorf("the feature registers that KVM has: %w", err)
	}
	for _, r := range featureMSRs {
		value := "none"
		if slices.Contains(known, r.index) {
			v, err := k.FeatureMSR(r.index)
			if err != nil {
				return parts, fmt.Errorf("the feature register %s: %w", r.name, err)
			}
			value = fmt.Sprintf("%#x", v)
		}
		parts = append(parts, Part{r.name, value})
	}

	saved, err := k.SavedMSRs()
	if err != nil {
		return parts, fmt.Errorf("the registers that KVM saves: %w", err)
	}
	parts = append(parts, Part{"saved-registers", registers(saved)})

	size, err := k.Extension(capXSAVE2)
	if err != nil {
		return parts, fmt.Errorf("the size of the saved CPU state: %w", err)
	}
	ignored = strings.TrimSpace(ignored)
	if ignored == "" {
		return parts, errors.New("the setting ignore_msrs of KVM is empty")
	}
	parts = append(parts, Part{"saved-state-bytes", fmt.Sprint(size)}, Part{"ignore_msrs", ignored})

	scales, err := k.Extension(capTSCControl)
	if err != nil {
		return parts, fmt.Errorf("whether KVM scales the clock: %w", err)
	}
	if scales == 0 {
		return parts, ErrNoClockScaling
	}
	return parts, nil
}

// features are leaves as text, without what differs between the CPUs of one host or never reaches
// a guest: the CPU's own number, its neighbours and caches, its name, and what is for VMs inside
// VMs, which Cloud Hypervisor hides. A leaf without any bit says nothing, and is left out too.
func features(leaves []Leaf) string {
	var out []string
	for _, l := range slices.SortedFunc(slices.Values(leaves), func(a, b Leaf) int {
		return cmp.Or(cmp.Compare(a.Function, b.Function), cmp.Compare(a.Index, b.Index))
	}) {
		switch l.Function {
		case 0x2, 0x4, 0x80000005, 0x80000006, 0x8000001d, // caches
			0xb, 0x1f, 0x8000001e, 0x80000026, // number and neighbours
			0x80000002, 0x80000003, 0x80000004, // name
			0x8000000a: // SVM
			continue
		case 0x1:
			l.EBX &= 0xffff  // above are the number of the CPU and that of its neighbours
			l.ECX &^= 1 << 5 // VMX
		case 0x80000001:
			l.ECX &^= 1 << 2 // SVM
		case 0x80000008:
			l.ECX = 0 // the number of cores. EAX has the size of addresses
		}
		if l.EAX|l.EBX|l.ECX|l.EDX != 0 {
			out = append(out, fmt.Sprintf("%x.%x:%x,%x,%x,%x", l.Function, l.Index, l.EAX, l.EBX, l.ECX, l.EDX))
		}
	}
	return strings.Join(out, " ")
}

// registers are indexes as text, without the registers for VMs inside VMs.
func registers(indexes []uint32) string {
	var out []string
	for _, i := range slices.Compact(slices.Sorted(slices.Values(indexes))) {
		if i >= 0x480 && i <= 0x491 { // MSR_IA32_VMX_*
			continue
		}
		out = append(out, fmt.Sprintf("%x", i))
	}
	return strings.Join(out, " ")
}

// cpuParts are the vendor, family, model and stepping of the CPUs in /proc/cpuinfo, which all have
// to be equal, also in their features, the size of their addresses and their microcode. KVM is
// asked only once, on any of them.
func cpuParts(cpuinfo io.Reader) ([]Part, error) {
	same := []string{"vendor_id", "cpu family", "model", "stepping", "flags", "address sizes", "microcode"}
	var first map[string]string
	check := func(cpu map[string]string) error {
		switch {
		case len(cpu) == 0:
			return nil
		case first == nil:
			first = cpu
			for _, k := range same {
				if cpu[k] == "" && k != "microcode" { // some VMs have none, and it is no part of the group
					return fmt.Errorf("/proc/cpuinfo does not say the %s of CPU %s", k, cpu["processor"])
				}
			}
			return nil
		}
		for _, k := range same {
			if cpu[k] != first[k] {
				return fmt.Errorf("the CPUs of this host differ: %s of CPU %s is %q, of CPU %s %q", k, first["processor"], first[k], cpu["processor"], cpu[k])
			}
		}
		return nil
	}
	sc := bufio.NewScanner(cpuinfo)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	cpu := map[string]string{}
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok {
			cpu[strings.TrimSpace(k)] = strings.TrimSpace(v)
			continue
		}
		if err := check(cpu); err != nil {
			return nil, err
		}
		cpu = map[string]string{}
	}
	if err := errors.Join(sc.Err(), check(cpu)); err != nil {
		return nil, err
	}
	if first == nil {
		return nil, errors.New("/proc/cpuinfo names no CPU")
	}
	return []Part{{"vendor", first["vendor_id"]}, {"family", first["cpu family"]}, {"model", first["model"]}, {"stepping", first["stepping"]}}, nil
}
