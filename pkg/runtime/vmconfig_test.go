// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

func TestConfigDiskMeta(t *testing.T) {
	rec := &vmstate.Record{Ref: vmstate.Ref{MachineID: "machine-1"}}
	for _, tc := range []struct {
		name, hostname, want string
	}{
		{"explicit hostname", "web-1", "web-1"},
		{"empty hostname", "", "machine-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := configDiskMeta(rec, &machinev1alpha1.MachineSpec{Hostname: tc.hostname})
			if got.InstanceID != "machine-1" || got.Hostname != tc.want {
				t.Errorf("config disk metadata = %+v, want instance machine-1 and hostname %s", got, tc.want)
			}
		})
	}
}

func vhostVolume(name, sock string, order uint32) *machinev1alpha1.Volume {
	return &machinev1alpha1.Volume{Name: name, BootOrder: order, Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_VhostUserBlkSocket{VhostUserBlkSocket: sock}}}
}

func TestVMConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "disk")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &machinev1alpha1.MachineSpec{
		Resources: &machinev1alpha1.Resources{CpuMillis: 1500, MemoryBytes: 512 << 20},
		Power:     machinev1alpha1.Power_POWER_ON,
		Volumes: []*machinev1alpha1.Volume{
			{Name: "data", ReadOnly: true, Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: "/dev/sdb"}}},
			vhostVolume("root", "/run/ectobase/ceph-volumeplugin/att/a1/vhost.sock", 1),
			blockVolume("file", file),
		},
	}
	got, err := json.Marshal(vmConfig(s))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cpus":{"boot_vcpus":2,"max_vcpus":2},"memory":{"size":536870912,"shared":true},"payload":{"firmware":"firmware.fd"},` +
		`"disks":[{"id":"vol-root","vhost_user":true,"vhost_socket":"vol-root.sock"},` +
		`{"id":"vol-data","path":"vol-data.blk","readonly":true,"direct":true,"image_type":"Raw"},` +
		`{"id":"vol-file","path":"vol-file.blk","image_type":"Raw"},` +
		`{"id":"config","path":"config.img","readonly":true,"image_type":"Raw"}],` +
		`"serial":{"mode":"Socket","socket":"serial.sock"},"console":{"mode":"Off"}}`
	if string(got) != want {
		t.Fatalf("vmConfig =\n%s\nwant\n%s", got, want)
	}
}

func TestNetConfig(t *testing.T) {
	tap := &machinev1alpha1.Interface{Name: "eth0", Mac: "52:54:00:00:00:01", Mtu: 9000, Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_Tap{Tap: &corev1alpha1.TapDevice{Name: "tap0", Queues: 4}}}}
	n, fds := netConfig(tap)
	if n.ID != "if-eth0" || n.Mac != "52:54:00:00:00:01" || n.Mtu != 9000 || n.NumQueues != 8 || fds != 4 || n.VhostUser {
		t.Fatalf("tap: %+v, %d fds", n, fds)
	}
	tap.GetDevice().GetTap().Queues = 0
	if n, fds := netConfig(tap); n.NumQueues != 2 || fds != 1 {
		t.Fatalf("tap without queues: %+v, %d fds", n, fds)
	}
	vu := &machinev1alpha1.Interface{Name: "eth1", Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_VhostUser{VhostUser: &corev1alpha1.VhostUserDevice{SocketPath: "/run/net.sock"}}}}
	if n, fds := netConfig(vu); !n.VhostUser || n.VhostSocket != "if-eth1.sock" || fds != 0 {
		t.Fatalf("vhost-user: %+v, %d fds", n, fds)
	}
}

func TestValidateSpec(t *testing.T) {
	res := &machinev1alpha1.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20}
	ok := func(mut func(*machinev1alpha1.MachineSpec)) *machinev1alpha1.MachineSpec {
		s := &machinev1alpha1.MachineSpec{Resources: res, Power: machinev1alpha1.Power_POWER_ON}
		mut(s)
		return s
	}
	for _, tt := range []struct {
		name   string
		spec   *machinev1alpha1.MachineSpec
		code   codes.Code
		reason string
	}{
		{"valid", ok(func(*machinev1alpha1.MachineSpec) {}), codes.OK, ""},
		{"a hostname", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = "web-1" }), codes.OK, ""},
		{"a 63 character hostname", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = "a" + strings.Repeat("b", 61) + "c" }), codes.OK, ""},
		{"a hostname with a dot", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = "web.example" }), codes.InvalidArgument, ""},
		{"an uppercase hostname", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = "Web" }), codes.InvalidArgument, ""},
		{"a hostname starting with a hyphen", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = "-web" }), codes.InvalidArgument, ""},
		{"a hostname ending with a hyphen", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = "web-" }), codes.InvalidArgument, ""},
		{"a 64 character hostname", ok(func(s *machinev1alpha1.MachineSpec) { s.Hostname = strings.Repeat("a", 64) }), codes.InvalidArgument, ""},
		{"no power", ok(func(s *machinev1alpha1.MachineSpec) { s.Power = 0 }), codes.InvalidArgument, ""},
		{"no memory", ok(func(s *machinev1alpha1.MachineSpec) { s.Resources = &machinev1alpha1.Resources{CpuMillis: 1} }), codes.InvalidArgument, ""},
		{"too much user data", ok(func(s *machinev1alpha1.MachineSpec) { s.UserData = make([]byte, 1<<20+1) }), codes.InvalidArgument, ""},
		{"a bad volume name", ok(func(s *machinev1alpha1.MachineSpec) { s.Volumes = append(s.Volumes, vhostVolume("../x", "/s", 0)) }), codes.InvalidArgument, ""},
		{"a volume twice", ok(func(s *machinev1alpha1.MachineSpec) {
			s.Volumes = append(s.Volumes, vhostVolume("a", "/s", 0), vhostVolume("a", "/t", 0))
		}), codes.InvalidArgument, ""},
		{"a volume without a device", ok(func(s *machinev1alpha1.MachineSpec) {
			s.Volumes = append(s.Volumes, &machinev1alpha1.Volume{Name: "a"})
		}), codes.InvalidArgument, ""},
		{"a connection", ok(func(s *machinev1alpha1.MachineSpec) {
			s.Volumes = append(s.Volumes, &machinev1alpha1.Volume{Name: "a", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_Connection{Connection: &corev1alpha1.VolumeConnection{Driver: "ceph-rbd"}}}})
		}), codes.FailedPrecondition, eristatus.ReasonUnsupported},
		{"encryption", ok(func(s *machinev1alpha1.MachineSpec) {
			v := vhostVolume("a", "/s", 0)
			v.Encryption = &corev1alpha1.AtRestKey{KeyId: "k"}
			s.Volumes = append(s.Volumes, v)
		}), codes.FailedPrecondition, eristatus.ReasonUnsupported},
		{"a macvtap", ok(func(s *machinev1alpha1.MachineSpec) {
			s.Interfaces = append(s.Interfaces, &machinev1alpha1.Interface{Name: "e", Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_Macvtap{Macvtap: &corev1alpha1.MacvtapDevice{Name: "m"}}}})
		}), codes.FailedPrecondition, eristatus.ReasonUnsupported},
		{"a tap without a name", ok(func(s *machinev1alpha1.MachineSpec) {
			s.Interfaces = append(s.Interfaces, &machinev1alpha1.Interface{Name: "e", Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_Tap{Tap: &corev1alpha1.TapDevice{}}}})
		}), codes.InvalidArgument, ""},
	} {
		err := validateSpec(tt.spec)
		if status.Code(err) != tt.code || eristatus.Reason(err) != tt.reason {
			t.Errorf("%s: %v, want %v %q", tt.name, err, tt.code, tt.reason)
		}
	}
}

func TestBadHostnameLeavesNothing(t *testing.T) {
	store, err := vmstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, tracker: subject.NewTracker(subject.NodeTier), locks: map[string]*machineLock{}}
	bad := spec("")
	bad.Hostname = "web.example"
	r := ref("m", "machine", 1)
	if _, err := s.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: bad}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateMachine with a bad hostname: %v, want InvalidArgument", err)
	}
	if ids, err := store.IDs(); err != nil || len(ids) != 0 {
		t.Errorf("the refused machine left %v, %v", ids, err)
	}
	if subjects := s.tracker.SubjectIDs(); len(subjects) != 0 {
		t.Errorf("the refused machine left the subjects %v", subjects)
	}
}

// A volume whose device is of a kind that this runtime does not know is
// INVALID_ARGUMENT, in CreateMachine before anything is written. Field 4 was the
// empty disk of earlier versions, and core may add a kind that is unknown here.
func TestAnUnknownDeviceKindIsRefused(t *testing.T) {
	store, err := vmstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, tracker: subject.NewTracker(subject.NodeTier), locks: map[string]*machineLock{}}
	for name, kind := range map[string]protowire.Number{"none": 0, "the former empty disk": 4, "a later kind": 1000} {
		dev := &corev1alpha1.VolumeDevice{}
		if kind != 0 {
			// The message {1: 1048576}, as the empty disk's size was.
			msg := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1<<20)
			if err := proto.Unmarshal(protowire.AppendBytes(protowire.AppendTag(nil, kind, protowire.BytesType), msg), dev); err != nil {
				t.Fatal(err)
			}
		}
		vol, r := &machinev1alpha1.Volume{Name: "data", Device: dev}, ref("m", "machine", 1)
		if _, err := s.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: spec("", vol)}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: CreateMachine: %v, want InvalidArgument", name, err)
		}
		if _, err := s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: vol, Order: order()}); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "no device") {
			t.Errorf("%s: AttachVolume: %v, want InvalidArgument", name, err)
		}
	}
	if ids, err := store.IDs(); err != nil || len(ids) != 0 {
		t.Errorf("the refused machines left %v, %v", ids, err)
	}
	if subjects := s.tracker.SubjectIDs(); len(subjects) != 0 {
		t.Errorf("the refused machines left the subjects %v", subjects)
	}
}

// A serial number that a disk cannot have is refused, and one that it can have is the
// disk's.
func TestSerialNumber(t *testing.T) {
	for serial, want := range map[string]codes.Code{
		"": codes.OK, "3829fff8-6ede-4146-a": codes.OK, "!~": codes.OK,
		"3829fff8-6ede-4146-ab": codes.InvalidArgument, "two words": codes.InvalidArgument, "tab\t": codes.InvalidArgument, "é": codes.InvalidArgument, "\x7f": codes.InvalidArgument,
	} {
		v := blockVolume("data", "/dev/null")
		v.Serial = serial
		if err := validateVolume(v); status.Code(err) != want {
			t.Errorf("the serial number %q: %v, want %v", serial, err, want)
		}
		if got := diskConfig(v).Serial; got != serial {
			t.Errorf("the disk's serial number is %q, want %q", got, serial)
		}
	}
	// The backend of a vhost-user disk answers the guest.
	v := vhostVolume("data", "/run/vub.sock", 0)
	v.Serial = "3829fff8"
	if got := diskConfig(v).Serial; got != "" {
		t.Errorf("a vhost-user disk has the serial number %q, which the guest never sees", got)
	}
	have := chapi.DiskConfig{Path: "a", Serial: "1"}
	for want, same := range map[string]bool{"1": true, "2": false, "": false} {
		if got := sameDisk(have, chapi.DiskConfig{Path: "a", Serial: want}); got != same {
			t.Errorf("a disk with the serial number 1 is the one that wants %q: %v, want %v", want, got, same)
		}
	}
}

// A call on a volume that does not say its order is refused.
func TestOrderIsRequired(t *testing.T) {
	s := &Server{}
	if _, err := s.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: ref("m", "machine", 1), Volume: blockVolume("data", "/dev/null")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("AttachVolume: %v, want InvalidArgument", err)
	}
	if _, err := s.DetachVolume(t.Context(), &machinev1alpha1.DetachVolumeRequest{Ref: ref("m", "machine", 1), Name: "data"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("DetachVolume: %v, want InvalidArgument", err)
	}
}

func TestOrderedVolumes(t *testing.T) {
	vols := []*machinev1alpha1.Volume{vhostVolume("a", "/a", 0), vhostVolume("b", "/b", 2), vhostVolume("c", "/c", 0), vhostVolume("d", "/d", 1)}
	if got := names(orderedVolumes(vols)); !slices.Equal(got, []string{"d", "b", "a", "c"}) {
		t.Fatalf("order %v", got)
	}
}

func TestLimits(t *testing.T) {
	s := &machinev1alpha1.MachineSpec{Resources: &machinev1alpha1.Resources{CpuMillis: 1500, MemoryBytes: 256 << 20}}
	if got := limits(s, 64<<20); got != (launcher.Limits{MemoryMax: 320 << 20, CPUQuota: 1500 * time.Millisecond, CPUWeight: 150}) {
		t.Fatalf("limits %+v", got)
	}
}

func TestLiveRefusal(t *testing.T) {
	block := &machinev1alpha1.Volume{Name: "b", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: "/dev/sdb"}}}
	for _, tt := range []struct {
		vols []*machinev1alpha1.Volume
		want string
	}{
		{nil, ""},
		{[]*machinev1alpha1.Volume{block}, ""},
		{[]*machinev1alpha1.Volume{block, vhostVolume("r", "/s", 0)}, "vhost-user-blk live migration unsupported"},
	} {
		if got := liveRefusal(&machinev1alpha1.MachineSpec{Volumes: tt.vols}); got != tt.want {
			t.Errorf("liveRefusal(%v) = %q, want %q", names(tt.vols), got, tt.want)
		}
	}
}

func TestCheckStateDir(t *testing.T) {
	if err := checkStateDir("/var/lib/ectobase-ch"); err != nil {
		t.Fatalf("the default state directory: %v", err)
	}
	if err := checkStateDir("/" + strings.Repeat("d", 30)); err == nil {
		t.Fatal("a state directory too long for a machine's sockets was accepted")
	}
}

// New refuses a state directory too long for the machines' sockets, before
// any machine is created.
func TestNewRefusesALongStateDir(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 40))
	_, err := New(t.Context(), Config{StateDir: long, Launcher: &failingKill{}, CloudHypervisor: "/nonexistent/cloud-hypervisor", Firmware: "/nonexistent/fw"})
	if err == nil || !strings.Contains(err.Error(), "StateDir") {
		t.Fatalf("New with a long StateDir: %v, want an error naming StateDir", err)
	}
}

// A block_path is opened O_DIRECT unless the runtime sees that it is not a
// block device. A path it cannot see, as a krbd mapping in a pod without the
// host's /dev, is opened O_DIRECT (Decision 28).
func TestDiskConfigDirect(t *testing.T) {
	file := filepath.Join(t.TempDir(), "disk.raw")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{
		"/dev/rbd7-not-here": true,
		file:                 false,
		"/dev/null":          false,
		t.TempDir():          false,
	}
	if dev := someBlockDevice(); dev != "" {
		paths[dev] = true
	} else {
		t.Log("no block device in /dev: only TestVMConfig's /dev/sdb covers one")
	}
	for p, want := range paths {
		d := diskConfig(&machinev1alpha1.Volume{Name: "v", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: p}}})
		if d.Direct != want || d.VhostUser || d.ImageType != "Raw" {
			t.Errorf("diskConfig(%s) = %+v, want Direct %v", p, d, want)
		}
	}
	if d := diskConfig(vhostVolume("r", "/run/vhost.sock", 0)); d.Direct || !d.VhostUser {
		t.Errorf("diskConfig(vhost-user-blk) = %+v, want VhostUser and not Direct", d)
	}
}

// someBlockDevice is a block device in /dev, or "".
func someBlockDevice() string {
	for _, pat := range []string{"/dev/loop[0-9]*", "/dev/nvme*n*", "/dev/sd*", "/dev/vd*", "/dev/xvd*"} {
		ms, _ := filepath.Glob(pat)
		for _, m := range ms {
			if fi, err := os.Stat(m); err == nil && fi.Mode()&os.ModeDevice != 0 && fi.Mode()&os.ModeCharDevice == 0 {
				return m
			}
		}
	}
	return ""
}
