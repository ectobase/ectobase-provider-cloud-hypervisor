// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase/eri/capability"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/version"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/guestcpu"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
)

// The Identity capabilities (identity.proto).
const (
	ContractVersion          = "v1alpha1"
	CapabilityLiveMigration  = "eri.ectobase.dev/live-migration"
	CapabilityMigrationGroup = "eri.ectobase.dev/migration-group"
	// CapabilityMigrationDurableCancellation: the provider keeps every
	// migration attempt's tombstone and outcome in its machine's record,
	// saved before it answers, until DeleteMachine retires the source.
	CapabilityMigrationDurableCancellation = "eri.ectobase.dev/migration-durable-cancellation"
	// CapabilityMigrationPausedReceive: the provider receives a migration
	// paused (the relay's paused completion) and resumes it only on a
	// validated Promote, for PinnedVMM only (ERI MachineRuntime.Promote).
	CapabilityMigrationPausedReceive = "eri.ectobase.dev/migration-paused-receive"
	CapabilityDeviceKinds            = "eri.ectobase.dev/device-kinds"
)

// identity is the Identity service of the MachineRuntime endpoint.
type identity struct {
	identityv1alpha1.UnimplementedIdentityServer
	s *Server
	// readyDeadline bounds Probe's launcher check.
	readyDeadline time.Duration
	// instanceID names this process of the daemon: random at every start,
	// and never stored (identity.proto, GetInfoResponse.instance_id).
	instanceID string

	// mu guards running, the launcher check in flight, and noTrust, why the host's TLS
	// files were of no use when a probe last read them ("" if they were).
	mu      sync.Mutex
	running *check
	noTrust string
}

// ProbeReadyDeadline is how long Probe waits for the systemd manager before
// it answers not ready; the chart's readiness probe waits longer.
const ProbeReadyDeadline = 2 * time.Second

func newIdentity(s *Server) *identity {
	return &identity{s: s, readyDeadline: ProbeReadyDeadline, instanceID: rand.Text()}
}

func (s *Server) registerIdentity(g *grpc.Server) {
	identityv1alpha1.RegisterIdentityServer(g, newIdentity(s))
}

// Capabilities are the endpoint's capabilities: the network device kinds
// it plugs, its guest hostname support, the calls that are safe to repeat and, with live migration enabled,
// live migration, its durable
// cancellation of attempts, its paused receive, and the migration group.
// A host that has no group (hostGroup), whose cgroup freezer does not work, or whose VMM
// is not PinnedVMM, reports live migration "false" and no migration group.
func (s *Server) Capabilities() map[string]string {
	caps := map[string]string{
		capability.GuestHostname: "true",
		CapabilityDeviceKinds:    corev1alpha1.DeviceKind_DEVICE_KIND_TAP.String() + "," + corev1alpha1.DeviceKind_DEVICE_KIND_VHOST_USER.String(),
		// An AttachVolume is ordered by its number (vmstate.Record.VolumeOrder),
		// a detached interface stays on record (DetachedInterfaces), and a repeat asks
		// the VMM what became of the call before.
		capability.SafeRetry: capability.SafeRetryAttachVolume + "," + capability.SafeRetryAttachInterface,
	}
	switch {
	case s.cfg.Migration != nil && (s.group == "" || s.freezerProblem() != "" || s.vmmVersion != PinnedVMM):
		caps[CapabilityLiveMigration] = "false"
	case s.cfg.Migration != nil:
		caps[CapabilityLiveMigration] = "true"
		caps[CapabilityMigrationDurableCancellation] = "true"
		caps[CapabilityMigrationPausedReceive] = "true"
		caps[CapabilityMigrationGroup] = s.group
	}
	return caps
}

func (i *identity) GetInfo(context.Context, *identityv1alpha1.GetInfoRequest) (*identityv1alpha1.GetInfoResponse, error) {
	return &identityv1alpha1.GetInfoResponse{
		Provider: version.Provider,
		Version:  version.Version,
		Services: []string{
			string(identityv1alpha1.File_ectobase_eri_identity_v1alpha1_identity_proto.Services().ByName("Identity").FullName()),
			string(machinev1alpha1.File_ectobase_eri_machine_v1alpha1_machine_proto.Services().ByName("MachineRuntime").FullName()),
		},
		Capabilities:    i.s.Capabilities(),
		ContractVersion: ContractVersion,
		InstanceId:      i.instanceID,
	}, nil
}

// Probe is ready while the launcher answers within readyDeadline (2 s,
// below the chart's 4 s probe timeout): a manager that does not answer
// in time makes the answer "not ready", not a timeout. The check runs in
// one goroutine at a time (launcherCheck), so probes against a stuck
// manager share it instead of piling up. Liveness does not call Probe
// (the probe subcommand calls GetInfo), so a slow manager never restarts
// the daemon.
func (i *identity) Probe(ctx context.Context, _ *identityv1alpha1.ProbeRequest) (*identityv1alpha1.ProbeResponse, error) {
	c := i.launcherCheck()
	timer := time.NewTimer(i.readyDeadline)
	defer timer.Stop()
	select {
	case <-c.done:
		return &identityv1alpha1.ProbeResponse{Ready: c.ok, InstanceId: i.instanceID, TrustNumber: i.trustNumber()}, nil
	case <-timer.C:
	case <-ctx.Done():
	}
	return &identityv1alpha1.ProbeResponse{Ready: false, InstanceId: i.instanceID}, nil
}

// trustNumber is the number of the bundle of CAs that a migration which starts now uses:
// 0 with live migration disabled, and while the host's TLS files are of no use.
func (i *identity) trustNumber() int64 {
	if i.s.cfg.Migration == nil {
		return 0
	}
	_, number, err := i.s.cfg.Migration.Files.Load()
	var why string
	if err != nil {
		why = err.Error()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if why != i.noTrust { // once for each reason: a probe comes every few seconds
		if i.noTrust = why; why != "" {
			i.s.log.Error("this host cannot migrate live, and reports that it has no CAs", "error", err)
		} else {
			i.s.log.Info("this host has what it needs to migrate live", "CAs", number)
		}
	}
	return number
}

// check is one launcher check: ok is set before done is closed.
type check struct {
	done chan struct{}
	ok   bool
}

// launcherCheckTimeout bounds a launcher check that outlives its probes,
// for a launcher that honours its context.
const launcherCheckTimeout = time.Minute

// launcherCheck returns the running launcher check, or starts one.
func (i *identity) launcherCheck() *check {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.running != nil {
		return i.running
	}
	c := &check{done: make(chan struct{})}
	i.running = c
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), launcherCheckTimeout)
		defer cancel()
		_, err := i.s.cfg.Launcher.List(ctx)
		c.ok = err == nil
		i.mu.Lock()
		i.running = nil
		i.mu.Unlock()
		close(c.done)
	}()
	return c
}

// hostGroup is the migration group of this host, what a live move needs equal on both hosts:
// what KVM makes of the CPU (guestcpu), the VMM's version line, the relays' protocol
// (migration.ProtocolVersion) and the firmware. guest is of the first two alone, which a guest
// relies on for as long as its VMM runs (vmstate.Record.Guest). It has its firmware in its memory,
// and the relays are those of now. Every part is logged, so two hosts can be compared by their logs.
// Without one of them, or on a host that is not fit for live moves, there is no group, and why says
// so: the VMs run, and move offline.
func (c Config) hostGroup(vmm string) (group, guest, why string) {
	ask := c.GuestCPU
	if ask == nil {
		ask = guestcpu.OfHost
	}
	parts, err := ask()
	if err == nil {
		parts = append(parts, guestcpu.Part{Name: "vmm", Value: vmm})
		guest = MigrationGroup(parts)
		var fw []byte
		if fw, err = os.ReadFile(c.Firmware); err == nil {
			sum := sha256.Sum256(fw)
			parts = append(parts, guestcpu.Part{Name: "relay", Value: migration.ProtocolVersion}, guestcpu.Part{Name: "firmware", Value: hex.EncodeToString(sum[:])})
		}
	}
	for _, p := range parts {
		c.Log.Info("a part of the migration group", "part", p.Name, "value", p.Value)
	}
	if err != nil {
		return "", "", err.Error()
	}
	group = MigrationGroup(parts)
	c.Log.Info("the migration group", "group", group, "guest", guest)
	return group, guest, ""
}

// MigrationGroup is the SHA-256 of parts. Of all of them it is the migration-group capability.
func MigrationGroup(parts []guestcpu.Part) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%s=%s\n", p.Name, p.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}
