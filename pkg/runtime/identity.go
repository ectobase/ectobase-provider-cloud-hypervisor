// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"google.golang.org/grpc"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/version"
)

// The Identity capabilities (identity.proto).
const (
	ContractVersion          = "v1alpha1"
	CapabilityLiveMigration  = "eri.ectobase.dev/live-migration"
	CapabilityMigrationGroup = "eri.ectobase.dev/migration-group"
	CapabilityDeviceKinds    = "eri.ectobase.dev/device-kinds"
)

// identity is the Identity service of the MachineRuntime endpoint.
type identity struct {
	identityv1alpha1.UnimplementedIdentityServer
	s *Server
}

func (s *Server) registerIdentity(g *grpc.Server) {
	identityv1alpha1.RegisterIdentityServer(g, &identity{s: s})
}

// Capabilities are the endpoint's capabilities: live migration (unless
// disabled), the network device kinds it plugs, and its migration group.
func (s *Server) Capabilities() (map[string]string, error) {
	group, err := s.migrationGroup()
	if err != nil {
		return nil, err
	}
	caps := map[string]string{
		CapabilityDeviceKinds:    corev1alpha1.DeviceKind_DEVICE_KIND_TAP.String() + "," + corev1alpha1.DeviceKind_DEVICE_KIND_VHOST_USER.String(),
		CapabilityMigrationGroup: group,
	}
	if s.cfg.Migration != nil {
		caps[CapabilityLiveMigration] = "true"
	}
	return caps, nil
}

func (i *identity) GetInfo(context.Context, *identityv1alpha1.GetInfoRequest) (*identityv1alpha1.GetInfoResponse, error) {
	caps, err := i.s.Capabilities()
	if err != nil {
		return nil, unavailable("capabilities: %v", err)
	}
	return &identityv1alpha1.GetInfoResponse{
		Provider: version.Provider,
		Version:  version.Version,
		Services: []string{
			string(identityv1alpha1.File_ectobase_eri_identity_v1alpha1_identity_proto.Services().ByName("Identity").FullName()),
			string(machinev1alpha1.File_ectobase_eri_machine_v1alpha1_machine_proto.Services().ByName("MachineRuntime").FullName()),
		},
		Capabilities:    caps,
		ContractVersion: ContractVersion,
	}, nil
}

// Probe is ready while the launcher answers.
func (i *identity) Probe(ctx context.Context, _ *identityv1alpha1.ProbeRequest) (*identityv1alpha1.ProbeResponse, error) {
	_, err := i.s.cfg.Launcher.List(ctx)
	return &identityv1alpha1.ProbeResponse{Ready: err == nil}, nil
}

// migrationGroup hashes what a live migration needs equal on both hosts:
// the CPU, the VMM version and the firmware.
func (s *Server) migrationGroup() (string, error) {
	cpuinfo, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return "", err
	}
	defer func() { _ = cpuinfo.Close() }()
	cpu, err := cpuIdentity(cpuinfo)
	if err != nil {
		return "", err
	}
	fw, err := os.ReadFile(s.cfg.Firmware)
	if err != nil {
		return "", err
	}
	return MigrationGroup(cpu, s.chVersion, fw), nil
}

// MigrationGroup is the migration-group capability: the SHA-256 of the
// CPU identity (cpuIdentity), the VMM's version line and the firmware's
// digest.
func MigrationGroup(cpu, chVersion string, firmware []byte) string {
	fw := sha256.Sum256(firmware)
	sum := sha256.Sum256([]byte(cpu + "ch=" + chVersion + "\nfirmware=" + hex.EncodeToString(fw[:]) + "\n"))
	return hex.EncodeToString(sum[:])
}

// cpuIdentity reads the first processor of /proc/cpuinfo: vendor, family,
// model, stepping and the sorted flags.
func cpuIdentity(r io.Reader) (string, error) {
	fields := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if len(fields) > 0 {
				break
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	flags := strings.Fields(fields["flags"])
	slices.Sort(flags)
	flags = slices.Compact(flags)
	if fields["vendor_id"] == "" {
		return "", fmt.Errorf("/proc/cpuinfo has no vendor_id")
	}
	return fmt.Sprintf("vendor=%s\nfamily=%s\nmodel=%s\nstepping=%s\nflags=%s\n",
		fields["vendor_id"], fields["cpu family"], fields["model"], fields["stepping"], strings.Join(flags, ",")), nil
}
