// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

// The VM states of VmInfo.State (cloud-hypervisor's VmState). A VM that was
// shut down, by vm.shutdown or by the guest, is Created again.
const (
	StateCreated  = "Created"
	StateRunning  = "Running"
	StateShutdown = "Shutdown"
	StatePaused   = "Paused"
)

// VmConfig is the part of cloud-hypervisor's VmConfig the provider uses.
type VmConfig struct {
	Cpus    *CpusConfig    `json:"cpus,omitempty"`
	Memory  *MemoryConfig  `json:"memory,omitempty"`
	Payload PayloadConfig  `json:"payload"`
	Disks   []DiskConfig   `json:"disks,omitempty"`
	Net     []NetConfig    `json:"net,omitempty"`
	Serial  *ConsoleConfig `json:"serial,omitempty"`
	Console *ConsoleConfig `json:"console,omitempty"`
}

// PayloadConfig is what the VM boots.
type PayloadConfig struct {
	Firmware string `json:"firmware,omitempty"`
}

// CpusConfig sizes the vCPUs.
type CpusConfig struct {
	BootVcpus int `json:"boot_vcpus"`
	MaxVcpus  int `json:"max_vcpus"`
}

// MemoryConfig sizes guest memory. Shared memory is required by vhost-user
// devices (CH: "Using vhost-user requires using shared memory or huge
// pages").
type MemoryConfig struct {
	Size   int64 `json:"size"`
	Shared bool  `json:"shared,omitempty"`
}

// DiskConfig is a virtio-blk device: a file (Path, ImageType "Raw") or a
// vhost-user-blk socket (VhostUser, VhostSocket).
type DiskConfig struct {
	ID       string `json:"id,omitempty"`
	Path     string `json:"path,omitempty"`
	Readonly bool   `json:"readonly,omitempty"`
	// Direct opens the file O_DIRECT, past the host's page cache.
	Direct      bool   `json:"direct,omitempty"`
	VhostUser   bool   `json:"vhost_user,omitempty"`
	VhostSocket string `json:"vhost_socket,omitempty"`
	ImageType   string `json:"image_type,omitempty"`
	// Serial is what the guest sees as the disk's serial number, at most 20
	// bytes. Without one, it sees a number that the VMM makes from the file's
	// device and inode on the host. A vhost-user disk's is its backend's.
	Serial string `json:"serial,omitempty"`
}

// NetConfig is a virtio-net device. A tap is never named: its file
// descriptors are passed with the request (AddNet), so that a migration
// target can pass its own (ReceiveMigrationData.ExternalFds).
type NetConfig struct {
	ID          string `json:"id,omitempty"`
	Mac         string `json:"mac,omitempty"`
	Mtu         int    `json:"mtu,omitempty"`
	NumQueues   int    `json:"num_queues,omitempty"`
	VhostUser   bool   `json:"vhost_user,omitempty"`
	VhostSocket string `json:"vhost_socket,omitempty"`
}

// ConsoleConfig is the serial port or the virtio console: Mode "Socket"
// with Socket, or "Off".
type ConsoleConfig struct {
	Mode   string `json:"mode"`
	Socket string `json:"socket,omitempty"`
}

// VmInfo is vm.info's answer.
type VmInfo struct {
	Config VmConfig `json:"config"`
	State  string   `json:"state"`
	// DeviceTree is the booted VM's devices by id. vm.remove-device drops
	// a device from Config at once, but from the device tree only once the
	// guest ejected it.
	DeviceTree map[string]DeviceNode `json:"device_tree,omitempty"`
}

// DeviceNode is a device of the device tree.
type DeviceNode struct {
	ID string `json:"id"`
	// PciBdf is the device's address on the PCI bus. A virtio device has none:
	// the node of its PCI function has, its parent.
	PciBdf string `json:"pci_bdf,omitempty"`
}

// PCISlots is how many devices a PCI bus has (cloud-hypervisor's NUM_DEVICE_IDS).
const PCISlots = 32

// FreeSlots is how many devices can still be added. All are on one bus, whose first slot
// is its root's. A VM that is off has no device tree: then each disk and each net of its
// config takes one, and the random device, which every VM has.
func (i *VmInfo) FreeSlots() int {
	if i.DeviceTree == nil {
		return PCISlots - 2 - len(i.Config.Disks) - len(i.Config.Net)
	}
	free := PCISlots - 1
	for _, n := range i.DeviceTree {
		if n.PciBdf != "" {
			free--
		}
	}
	return free
}

// Has reports whether the VM has device id: in its config, or in its
// device tree while the guest has not ejected it.
func (i *VmInfo) Has(id string) bool {
	if _, ok := i.DeviceTree[id]; ok {
		return true
	}
	return i.Disk(id) != nil || i.Net(id) != nil
}

// Disk is the config's disk id, or nil.
func (i *VmInfo) Disk(id string) *DiskConfig {
	for k := range i.Config.Disks {
		if i.Config.Disks[k].ID == id {
			return &i.Config.Disks[k]
		}
	}
	return nil
}

// Net is the config's net id, or nil.
func (i *VmInfo) Net(id string) *NetConfig {
	for k := range i.Config.Net {
		if i.Config.Net[k].ID == id {
			return &i.Config.Net[k]
		}
	}
	return nil
}

// PingResponse is vmm.ping's answer.
type PingResponse struct {
	BuildVersion string `json:"build_version"`
	Version      string `json:"version"`
	Pid          int64  `json:"pid"`
}

// SendMigrationData starts a migration (vm.send-migration).
type SendMigrationData struct {
	DestinationURL string `json:"destination_url"`
}

// ReceiveMigrationData prepares a migration target
// (vm.receive-migration).
type ReceiveMigrationData struct {
	ReceiverURL string          `json:"receiver_url"`
	ExternalFds []ExternalFdSet `json:"external_fds,omitempty"`
}

// ExternalFdSet announces ExpectedFds file descriptors, passed with the
// request, for the net device Target.Net.ID. The descriptors of all sets
// are passed in the order of the sets.
type ExternalFdSet struct {
	Target      ExternalFdTarget `json:"target"`
	ExpectedFds int              `json:"expected_fds"`
}

// ExternalFdTarget names the device whose descriptors are replaced.
type ExternalFdTarget struct {
	Net *DeviceID `json:"Net,omitempty"`
}

// DeviceID is a device's id.
type DeviceID struct {
	ID string `json:"id"`
}
