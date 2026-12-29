// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package guestcpu

import (
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// answers are made-up answers of KVM.
type answers struct {
	leaves          []Leaf
	saved, features []uint32
	values          map[uint32]uint64
	xsave, scales   int
	fails           string
}

var errNoAnswer = errors.New("no answer")

func (a *answers) err(call string) error {
	if a.fails == call {
		return errNoAnswer
	}
	return nil
}

func (a *answers) SupportedCPUID() ([]Leaf, error)     { return a.leaves, a.err("cpuid") }
func (a *answers) SavedMSRs() ([]uint32, error)        { return a.saved, a.err("saved") }
func (a *answers) FeatureMSRs() ([]uint32, error)      { return a.features, a.err("features") }
func (a *answers) FeatureMSR(i uint32) (uint64, error) { return a.values[i], a.err("feature") }
func (a *answers) Extension(cap uintptr) (int, error) {
	if cap == capXSAVE2 {
		return a.xsave, a.err("xsave")
	}
	return a.scales, a.err("scales")
}

const twoCPUs = `processor	: 0
vendor_id	: AuthenticAMD
cpu family	: 25
model		: 97
stepping	: 2
microcode	: 0xa601206
cpu MHz		: 4500.1
flags		: fpu vme sse2 avx2
address sizes	: 48 bits physical, 48 bits virtual

processor	: 1
vendor_id	: AuthenticAMD
cpu family	: 25
model		: 97
stepping	: 2
microcode	: 0xa601206
cpu MHz		: 3000.7
flags		: fpu vme sse2 avx2
address sizes	: 48 bits physical, 48 bits virtual

`

// host is what a host is asked, as a test changes it.
type host struct {
	answers
	cpuinfo, ignored string
}

func aHost() *host {
	return &host{cpuinfo: twoCPUs, ignored: "N\n", answers: answers{
		leaves: []Leaf{{Function: 1, EAX: 0xa60f12, EBX: 0x04200800, ECX: 0xfed83203, EDX: 0x178bfbff}, {Function: 7, EBX: 0xf1bf97a9},
			{Function: 0xb, Index: 1, EDX: 4}, {Function: 0x80000001, ECX: 0x75c237ff}, {Function: 0x80000008, EAX: 0x3030, EBX: 0x791ef257, ECX: 0x500f},
			{Function: 0x8000000a, EAX: 1, EDX: 0xff}, {Function: 0x8000001d, EAX: 0x4121}},
		saved: []uint32{0x174, 0x10, 0x480}, features: []uint32{0x10a, 0xc0011029}, values: map[uint32]uint64{0x10a: 0x2000000, 0xc0011029: 0x2},
		xsave: 4096, scales: 1}}
}

func (h *host) parts() ([]Part, error) {
	return Parts(&h.answers, strings.NewReader(h.cpuinfo), h.ignored)
}

func TestWhatHasToBeEqual(t *testing.T) {
	was, err := aHost().parts()
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		change func(*host)
		same   bool
	}{
		"another vendor":                  {change: func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, "AuthenticAMD", "GenuineIntel") }},
		"another family":                  {change: func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, "family	: 25", "family	: 26") }},
		"another model":                   {change: func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, ": 97", ": 98") }},
		"another stepping":                {change: func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, "stepping	: 2", "stepping	: 3") }},
		"KVM offers a feature less":       {change: func(h *host) { h.leaves[1].EBX &^= 1 << 5 }},
		"a new leaf":                      {change: func(h *host) { h.leaves = append(h.leaves, Leaf{Function: 0x80000021, EAX: 1}) }},
		"smaller physical addresses":      {change: func(h *host) { h.leaves[4].EAX = 0x3028 }},
		"a flaw to guard against":         {change: func(h *host) { h.values[0x10a] = 0 }},
		"a feature register that is new":  {change: func(h *host) { h.features = append(h.features, 0x345) }},
		"one register more is saved":      {change: func(h *host) { h.saved = append(h.saved, 0xda0) }},
		"another size of the saved state": {change: func(h *host) { h.xsave = 11008 }},
		"unknown registers are ignored":   {change: func(h *host) { h.ignored = "Y\n" }},
		"KVM was asked on another CPU": {same: true, change: func(h *host) {
			h.leaves[0].EBX = 0x07200800
			h.leaves[2].EDX = 7
			h.leaves[4].ECX = 0x700f
			h.leaves[6].EAX = 1
		}},
		"the leaves are in another order": {same: true, change: func(h *host) { slices.Reverse(h.leaves); slices.Reverse(h.saved) }},
		"a leaf that says nothing":        {same: true, change: func(h *host) { h.leaves = append(h.leaves, Leaf{Function: 0x15}) }},
		"VMs inside VMs": {same: true, change: func(h *host) {
			h.leaves[0].ECX |= 1 << 5
			h.leaves[3].ECX ^= 1 << 2
			h.leaves[5] = Leaf{Function: 0x8000000a}
			h.saved = h.saved[:2]
		}},
		"another microcode, equal answers": {same: true, change: func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, "0xa601206", "0xa601209") }},
		"a flag that KVM does not offer":   {same: true, change: func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, "avx2", "avx2 split_lock_detect") }},
	} {
		t.Run(name, func(t *testing.T) {
			h := aHost()
			tt.change(h)
			got, err := h.parts()
			if err != nil {
				t.Fatal(err)
			}
			if slices.Equal(got, was) != tt.same {
				t.Errorf("the parts are\n%v\nand of the other host\n%v\nwant them equal: %t", got, was, tt.same)
			}
		})
	}
}

// A host of which something is not known, or whose CPUs differ, has no parts to compare.
func TestAHostWithoutLiveMoves(t *testing.T) {
	second := func(old, now string) func(*host) {
		return func(h *host) {
			i := strings.LastIndex(twoCPUs, old)
			h.cpuinfo = twoCPUs[:i] + now + twoCPUs[i+len(old):]
		}
	}
	fails := func(call string) func(*host) { return func(h *host) { h.fails = call } }
	for name, tt := range map[string]struct {
		change func(*host)
		says   string
	}{
		"no word on the features":          {fails("cpuid"), "features that KVM offers"},
		"no list of the feature registers": {fails("features"), "feature registers"},
		"no value of one of them":          {fails("feature"), "ARCH_CAPABILITIES"},
		"no list of the saved registers":   {fails("saved"), "registers that KVM saves"},
		"no size of the saved state":       {fails("xsave"), "saved CPU state"},
		"no word on the clock":             {fails("scales"), "the clock"},
		"no setting":                       {func(h *host) { h.ignored = "" }, "ignore_msrs"},
		"no CPU":                           {func(h *host) { h.cpuinfo = "\n" }, "names no CPU"},
		"no size of the addresses":         {func(h *host) { h.cpuinfo = strings.ReplaceAll(twoCPUs, "address", "a") }, "address sizes"},
		"another model beside it":          {second(": 97", ": 98"), "model of CPU 0"},
		"another stepping beside it":       {second("stepping	: 2", "stepping	: 3"), "stepping"},
		"a CPU without a feature":          {second(" avx2", ""), "flags"},
		"a CPU with smaller addresses":     {second("48 bits physical", "46 bits physical"), "address sizes"},
		"a CPU with older microcode":       {second("0xa601206", "0xa601203"), "microcode"},
		"the clock cannot be scaled":       {func(h *host) { h.scales = 0 }, "scale"},
	} {
		t.Run(name, func(t *testing.T) {
			h := aHost()
			tt.change(h)
			if _, err := h.parts(); err == nil || !strings.Contains(err.Error(), tt.says) {
				t.Fatalf("error %v, want one that says %q", err, tt.says)
			}
		})
	}
	h := aHost()
	h.scales = 0
	if parts, err := h.parts(); !errors.Is(err, ErrNoClockScaling) || len(parts) == 0 {
		t.Fatalf("%v, %v: want the parts for the log all the same", parts, err)
	}
}

// This host's own KVM answers the same on each of its CPUs.
func TestEveryCPUOfThisHost(t *testing.T) {
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		t.Skip(err)
	} else {
		_ = f.Close()
	}
	runtime.LockOSThread() // and never unlocked: the thread ends with the test
	var may unix.CPUSet
	if err := unix.SchedGetaffinity(0, &may); err != nil {
		t.Fatal(err)
	}
	var first []Part
	for cpu := range len(may) * 64 {
		if !may.IsSet(cpu) {
			continue
		}
		var one unix.CPUSet
		one.Set(cpu)
		if err := unix.SchedSetaffinity(0, &one); err != nil {
			t.Fatal(err)
		}
		parts, err := OfHost()
		if err != nil && !errors.Is(err, ErrNoClockScaling) {
			t.Fatal(err)
		}
		if first == nil {
			first = parts
			for _, p := range parts {
				t.Logf("%s: %s", p.Name, p.Value)
			}
		} else if !slices.Equal(parts, first) {
			t.Fatalf("CPU %d:\n%v\nthe first one:\n%v", cpu, parts, first)
		}
	}
}
