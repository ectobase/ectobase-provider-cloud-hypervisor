// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// vmmDevices are the devices a VMM unit may open: KVM, the tun device, and
// block devices (a block_path volume: a krbd mapping, a disk). Taps come
// as descriptors.
var vmmDevices = []string{"/dev/kvm", "/dev/net/tun", "block-*"}

// vmmSandbox confines a VMM unit: it writes only the state and scratch
// directories and Config.WritablePaths (file-backed block_paths), and
// opens only vmmDevices.
func (s *Server) vmmSandbox() *launcher.Sandbox {
	if s.cfg.NoSandbox {
		return nil
	}
	paths := []string{s.cfg.StateDir, s.cfg.ScratchDir}
	for _, p := range s.cfg.WritablePaths {
		// "-": a path that does not exist (yet) is no error.
		paths = append(paths, "-"+p)
	}
	return &launcher.Sandbox{WritablePaths: paths, Devices: vmmDevices}
}

// relaySandbox confines a relay unit: it writes only the state directory
// (its markers, in the VM's directory), and opens no device. It reads the
// TLS files and reaches the manager's bus.
func (s *Server) relaySandbox() *launcher.Sandbox {
	if s.cfg.NoSandbox || s.relayUnsandboxed {
		return nil
	}
	return &launcher.Sandbox{WritablePaths: []string{s.cfg.StateDir}}
}
