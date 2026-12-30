// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/configdisk"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// vhostUserBlkLiveMigration gates live migration of machines with a
// vhost-user-blk volume. make spike found that qemu-storage-daemon answers GET_VRING_BASE without completing
// in-flight requests, so a request in flight at the switchover is lost and
// the guest's I/O hangs: such machines migrate offline only. Ceph volumes
// come as krbd block_paths, which live-migrate.
const vhostUserBlkLiveMigration = false

var validGuestHostname = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// The files of a machine's directory, the VMM's working directory. The VM
// config names them relatively, so a migration target, whose directory
// differs, resolves the same names to its own devices.
const (
	apiSocket     = "api.sock"
	serialSocket  = "serial.sock"
	eventsFile    = "events.json"
	configImage   = "config.img"
	migrateSocket = "migrate.sock"
	relaySocket   = "relay.sock"
	configDiskID  = "config"
	// firmwareFile links to the host's firmware: the VMM reads it at every
	// boot and reboot, and a migration target's points at its own.
	firmwareFile = "firmware.fd"
)

// maxSocketPath is the longest unix socket path (sun_path).
const maxSocketPath = 107

func volumeID(name string) string    { return "vol-" + name }
func interfaceID(name string) string { return "if-" + name }

// volumeFile is the file a volume's device has in the machine's
// directory: a link to volumePath.
func volumeFile(v *machinev1alpha1.Volume) string {
	if v.GetDevice().GetVhostUserBlkSocket() != "" {
		return volumeID(v.GetName()) + ".sock"
	}
	return volumeID(v.GetName()) + ".blk"
}

// volumePath is the volume's vhost-user-blk socket, or its block device or
// file: the devices that validateVolume lets through.
func volumePath(v *machinev1alpha1.Volume) string {
	return cmp.Or(v.GetDevice().GetVhostUserBlkSocket(), v.GetDevice().GetBlockPath())
}

// interfaceFile is a vhost-user interface's socket link.
func interfaceFile(i *machinev1alpha1.Interface) string { return interfaceID(i.GetName()) + ".sock" }

// queues is a tap's queue pairs: at least one.
func queues(t *corev1alpha1.TapDevice) int { return max(int(t.GetQueues()), 1) }

// maxSerial is the longest serial number of a virtio disk.
const maxSerial = 20

// maxDevices is how many volumes and interfaces a machine can have: its PCI bus has a slot
// for each, and the root, the random device and the config disk take three.
const maxDevices = chapi.PCISlots - 3

// validateVolume checks a volume CreateMachine or AttachVolume names.
func validateVolume(v *machinev1alpha1.Volume) error {
	if !vmstate.ValidID(v.GetName()) {
		return status.Errorf(codes.InvalidArgument, "volume name %q is not valid", v.GetName())
	}
	if s := v.GetSerial(); len(s) > maxSerial || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return status.Errorf(codes.InvalidArgument, "volume %s: the serial number %q is not 1 to %d printable ASCII characters without a space", v.GetName(), s, maxSerial)
	}
	if v.GetEncryption() != nil {
		return eristatus.Unsupported("volume %s: encryption at rest is not supported", v.GetName())
	}
	d := v.GetDevice()
	switch {
	case d.GetVhostUserBlkSocket() != "", d.GetBlockPath() != "":
		return nil
	case d.GetConnection() != nil:
		return eristatus.Unsupported("volume %s: native connections (%s) are not supported; stage the volume", v.GetName(), d.GetConnection().GetDriver())
	default:
		return status.Errorf(codes.InvalidArgument, "volume %s has no device of a kind that this runtime knows", v.GetName())
	}
}

// validateInterface checks an interface CreateMachine or AttachInterface
// names.
func validateInterface(i *machinev1alpha1.Interface) error {
	if !vmstate.ValidID(i.GetName()) {
		return status.Errorf(codes.InvalidArgument, "interface name %q is not valid", i.GetName())
	}
	d := i.GetDevice()
	switch {
	case d.GetTap() != nil:
		if d.GetTap().GetName() == "" {
			return status.Errorf(codes.InvalidArgument, "interface %s: the tap has no name", i.GetName())
		}
		return nil
	case d.GetVhostUser() != nil:
		if d.GetVhostUser().GetSocketPath() == "" {
			return status.Errorf(codes.InvalidArgument, "interface %s: the vhost-user device has no socket", i.GetName())
		}
		return nil
	case d.GetVf() != nil, d.GetVdpa() != nil, d.GetMacvtap() != nil:
		return eristatus.Unsupported("interface %s: only tap and vhost-user devices are supported", i.GetName())
	default:
		return status.Errorf(codes.InvalidArgument, "interface %s has no device", i.GetName())
	}
}

// validateSpec checks a new machine's CreateMachine spec: its identity and
// power (validateIdentity), its hostname, user data and devices.
func validateSpec(spec *machinev1alpha1.MachineSpec) error {
	if err := validateIdentity(spec); err != nil {
		return err
	}
	return validateNew(spec)
}

// validateIdentity checks what a repeated CreateMachine is checked for:
// the power, and the identity's resources. A repeated Create that differs only
// in hostname, user data, power, interfaces or volumes succeeds (ERI spec §7.6), so its
// devices are never looked at: a source whose machine migrated away sends its
// volumes' native connections, which it no longer stages
// (computelet.MigratedAway).
func validateIdentity(spec *machinev1alpha1.MachineSpec) error {
	if spec.GetPower() == machinev1alpha1.Power_POWER_UNSPECIFIED {
		return status.Error(codes.InvalidArgument, "power must be POWER_ON or POWER_OFF")
	}
	if r := spec.GetResources(); r.GetCpuMillis() <= 0 || r.GetMemoryBytes() <= 0 {
		return status.Error(codes.InvalidArgument, "resources need cpu_millis and memory_bytes")
	}
	return nil
}

// validateNew checks what only a new machine is checked for: its hostname,
// user data, volumes and interfaces.
func validateNew(spec *machinev1alpha1.MachineSpec) error {
	if name := spec.GetHostname(); name != "" && !validGuestHostname.MatchString(name) {
		return status.Error(codes.InvalidArgument, "hostname must be one DNS-1123 label of at most 63 characters")
	}
	if n := len(spec.GetUserData()); n > configdisk.MaxUserData {
		return status.Errorf(codes.InvalidArgument, "user_data is %d bytes, more than %d", n, configdisk.MaxUserData)
	}
	names := map[string]bool{}
	for _, v := range spec.GetVolumes() {
		if err := validateVolume(v); err != nil {
			return err
		}
		if names["vol/"+v.GetName()] {
			return status.Errorf(codes.InvalidArgument, "volume %s is named twice", v.GetName())
		}
		names["vol/"+v.GetName()] = true
	}
	for _, i := range spec.GetInterfaces() {
		if err := validateInterface(i); err != nil {
			return err
		}
		if names["if/"+i.GetName()] {
			return status.Errorf(codes.InvalidArgument, "interface %s is named twice", i.GetName())
		}
		names["if/"+i.GetName()] = true
	}
	return nil
}

// direct reports whether a block_path is opened O_DIRECT: unless the
// runtime sees that it is not a block device (a file-backed volume under
// --vm-writable-paths, /dev/null). A path the runtime cannot see is taken
// for a block device: the VM runs as a host unit and may see devices the
// runtime does not (the runtime in a pod without the host's /dev, a krbd
// mapping in the host's). So buffered writes to shared storage never happen.
// A file that the runtime cannot see works too, but the VMM (v55) then gives
// the guest a disk whose logical blocks are at least as large as the file's
// direct I/O alignment. That can be 4096 bytes, and an image partitioned for
// 512 does not boot from it.
func direct(path string) bool {
	fi, err := os.Stat(path)
	return err != nil || fi.Mode()&os.ModeDevice != 0 && fi.Mode()&os.ModeCharDevice == 0
}

// diskConfig is a volume's virtio-blk device. A block_path is opened
// O_DIRECT unless the runtime sees that it is not a block device (direct):
// cloud-hypervisor flushes no raw disk before a migration's switchover, so
// writes cached in the source host's page cache would reach shared storage
// after the target resumed, or never (Decision 28).
func diskConfig(v *machinev1alpha1.Volume) chapi.DiskConfig {
	p := v.GetDevice().GetBlockPath()
	return diskConfigWithDirect(v, p != "" && direct(p))
}

// diskConfigWithDirect also lets an observer compare with the recorded
// open mode without a stat of the backing device.
func diskConfigWithDirect(v *machinev1alpha1.Volume, directIO bool) chapi.DiskConfig {
	d := chapi.DiskConfig{ID: volumeID(v.GetName())}
	if v.GetDevice().GetVhostUserBlkSocket() != "" {
		// Read-only is the backend's to enforce (VIRTIO_BLK_F_RO), and the
		// serial number its own to tell: the VMM ignores one for such a disk.
		d.VhostUser, d.VhostSocket = true, volumeFile(v)
		return d
	}
	d.Path, d.ImageType, d.Readonly, d.Serial = volumeFile(v), "Raw", v.GetReadOnly(), v.GetSerial()
	d.Direct = directIO
	return d
}

// netConfig is an interface's virtio-net device, and the number of tap
// descriptors it takes (0 for vhost-user).
func netConfig(i *machinev1alpha1.Interface) (chapi.NetConfig, int) {
	n := chapi.NetConfig{ID: interfaceID(i.GetName()), Mac: i.GetMac(), Mtu: int(i.GetMtu())}
	if vu := i.GetDevice().GetVhostUser(); vu != nil {
		n.VhostUser, n.VhostSocket, n.NumQueues = true, interfaceFile(i), 2
		return n, 0
	}
	q := queues(i.GetDevice().GetTap())
	n.NumQueues = 2 * q
	return n, q
}

// orderedVolumes sorts volumes by boot_order, which the firmware follows
// as device order; 0 (no order) keeps its place after the ordered ones.
func orderedVolumes(vols []*machinev1alpha1.Volume) []*machinev1alpha1.Volume {
	out := slices.Clone(vols)
	key := func(v *machinev1alpha1.Volume) uint64 {
		if v.GetBootOrder() == 0 {
			return 1 << 32
		}
		return uint64(v.GetBootOrder())
	}
	slices.SortStableFunc(out, func(a, b *machinev1alpha1.Volume) int { return cmp.Compare(key(a), key(b)) })
	return out
}

// vmConfig is the VM's vm.create config: the firmware (by its link in the
// machine's directory), vCPUs, shared memory, the volumes and then the
// config disk, the serial port on a socket. Nets are added after
// vm.create, with their tap descriptors.
func vmConfig(spec *machinev1alpha1.MachineSpec) *chapi.VmConfig {
	cpus := int(max((spec.GetResources().GetCpuMillis()+999)/1000, 1))
	cfg := &chapi.VmConfig{
		Cpus:    &chapi.CpusConfig{BootVcpus: cpus, MaxVcpus: cpus},
		Memory:  &chapi.MemoryConfig{Size: spec.GetResources().GetMemoryBytes(), Shared: true},
		Payload: chapi.PayloadConfig{Firmware: firmwareFile},
		Serial:  &chapi.ConsoleConfig{Mode: "Socket", Socket: serialSocket},
		Console: &chapi.ConsoleConfig{Mode: "Off"},
	}
	for _, v := range orderedVolumes(spec.GetVolumes()) {
		cfg.Disks = append(cfg.Disks, diskConfig(v))
	}
	cfg.Disks = append(cfg.Disks, chapi.DiskConfig{ID: configDiskID, Path: configImage, Readonly: true, ImageType: "Raw"})
	return cfg
}

// limits are the unit's limits: memory plus the overhead, and CPU time
// and weight in proportion to cpu_millis.
func limits(spec *machinev1alpha1.MachineSpec, overhead int64) launcher.Limits {
	millis := spec.GetResources().GetCpuMillis()
	return launcher.Limits{
		MemoryMax: uint64(spec.GetResources().GetMemoryBytes() + overhead),
		CPUQuota:  time.Duration(millis) * time.Millisecond,
		CPUWeight: uint64(min(max(millis/10, 1), 10000)),
	}
}

// liveRefusal says why the machine of spec cannot live-migrate, or "".
func liveRefusal(spec *machinev1alpha1.MachineSpec) string {
	for _, v := range spec.GetVolumes() {
		if v.GetDevice().GetVhostUserBlkSocket() != "" && !vhostUserBlkLiveMigration {
			return "vhost-user-blk live migration unsupported"
		}
	}
	return ""
}

// argv is the VMM's command line: the API socket and the event monitor in
// its working directory, and a VM that stays when the guest powers off.
func argv(binary string) []string {
	return []string{binary, "--api-socket", "path=" + apiSocket, "--event-monitor", "path=" + eventsFile, "--guest-shutdown-action", "shutdown-vm"}
}

// checkStateDir refuses a state directory too long for the sockets the
// server dials in the machines' directories, at the longest id.
func checkStateDir(root string) error {
	dir := filepath.Join(root, "vm", strings.Repeat("x", vmstate.MaxIDLen))
	if n := len(dir) + 1 + len(migrateSocket); n > maxSocketPath {
		return fmt.Errorf("%s is too long for the machines' sockets (%d > %d bytes)", root, n, maxSocketPath)
	}
	return nil
}
