// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
)

const target = corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET

func TestPrepareMigration(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 2)
	s := spec("", guestVolume(t))
	s.Interfaces = []*machinev1alpha1.Interface{tapInterface("eth0")}
	h.create(t, r, target, s)
	h.wait(t, r.Id, "AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Unknown {
		t.Fatalf("a target's VMM runs before PrepareMigration: %v", st.State)
	}

	attempt := unique("attempt")
	resp, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: attempt})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := resp.GetEndpoint()
	hostport, token, err := migration.ParseEndpoint(endpoint)
	if err != nil || hostport != h.cfg.Migration.Advertise {
		t.Fatalf("endpoint %q: %v", endpoint, err)
	}
	if !h.cfg.Migration.Listener.Pending(migration.HashToken(token)) {
		t.Fatal("the token is not registered")
	}
	// The VMM receives; its API answers nothing until the migration ends,
	// and GetMachine does not ask it.
	start := time.Now()
	h.wait(t, r.Id, "AWAITING_MIGRATION while receiving", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("GetMachine of a receiving target took %v", d)
	}
	if again, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: attempt}); err != nil || again.GetEndpoint() != endpoint {
		t.Fatalf("a repeated PrepareMigration: %v, %v; want %q", again, err, endpoint)
	}
	preparing := func(attempt string) func(*machinev1alpha1.Machine) bool {
		return func(m *machinev1alpha1.Machine) bool {
			return m.GetReceive().GetState() == machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PREPARING && m.GetReceive().GetAttemptId() == attempt
		}
	}
	h.wait(t, r.Id, "PREPARING for the attempt", preparing(attempt))
	// A waiting target is bound anew to another attempt, at its endpoint;
	// its relay admits a source of that attempt only.
	other := unique("attempt")
	if again, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: other}); err != nil || again.GetEndpoint() != endpoint {
		t.Fatalf("PrepareMigration of another attempt: %v, %v; want %q", again, err, endpoint)
	}
	h.wait(t, r.Id, "PREPARING for the other attempt", preparing(other))
	if bound, err := migration.ReadAttempt(filepath.Join(h.cfg.StateDir, "vm", r.Id)); err != nil || bound != other {
		t.Fatalf("the relay's bound attempt: %q, %v; want %q", bound, err, other)
	}

	// The token survives a restart: a new process has a new listener, and
	// the server registers the token again from the record.
	h.cfg.Migration.Listener.Unregister(migration.HashToken(token))
	h.restart(t)
	if !h.cfg.Migration.Listener.Pending(migration.HashToken(token)) {
		t.Fatal("the token was not registered again after a restart")
	}

	// Delete tears the receiver down and withdraws the token.
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Unknown {
		t.Fatalf("the receiver's unit is %v after Delete", st.State)
	}
	if h.cfg.Migration.Listener.Pending(migration.HashToken(token)) {
		t.Fatal("the token is still registered after Delete")
	}

	// An ACTIVE machine is no target.
	a := ref(unique("m"), unique("machine"), 1)
	h.create(t, a, active, spec(""))
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: a, AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonModeConflict {
		t.Fatalf("PrepareMigration of an ACTIVE machine: %v, want MODE_CONFLICT", err)
	}
}

func TestPrepareMigrationRefusals(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	vhost := &machinev1alpha1.Volume{Name: "root", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_VhostUserBlkSocket{VhostUserBlkSocket: filepath.Join(chtest.ShortDir(t, "vu-"), "vhost.sock")}}}
	for _, tt := range []struct {
		vol  *machinev1alpha1.Volume
		want string
	}{
		{emptyDisk("scratch", 1<<20), "machine has an EmptyDisk"},
		{vhost, "vhost-user-blk live migration unsupported"},
	} {
		r := ref(unique("m"), unique("machine"), 2)
		h.create(t, r, target, spec("", tt.vol))
		_, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: unique("attempt")})
		if eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("PrepareMigration of a machine with %s: %v, want UNSUPPORTED %q", tt.vol.GetName(), err, tt.want)
		}
	}
	off := newHost(t, nil)
	r := ref(unique("m"), unique("machine"), 2)
	off.create(t, r, target, spec(""))
	if _, err := off.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported {
		t.Errorf("PrepareMigration with live migration disabled: %v, want UNSUPPORTED", err)
	}
}

// A host whose TLS files are not there yet prepares nothing, and the computelet tries again.
// Once they are, it prepares, without a restart.
func TestPrepareMigrationTakesTheTLSFilesAsTheyAre(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "cell-ca.crt")
	var given string
	h := newHostWith(t, certtest.NewCA(t), func(c *Config) { given, c.Migration.Files.CA = c.Migration.Files.CA, bundle })
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 2)
	h.create(t, r, target, spec("", guestVolume(t)))
	req := &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: unique("attempt")}
	if _, err := h.client.PrepareMigration(ctx, req); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "TLS files") {
		t.Fatalf("PrepareMigration without the CAs: %v, want UNAVAILABLE", err)
	}
	if st, _ := h.cfg.Launcher.Status(ctx, r.Id); st.State != launcher.Unknown {
		t.Fatalf("it started the target's VMM: %v", st.State)
	}
	data, err := os.ReadFile(given)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.PrepareMigration(ctx, req); err != nil {
		t.Fatalf("PrepareMigration with them: %v", err)
	}
}

// A relay's configuration holds the host's key. One that its relay does not take is removed:
// by the call that wrote it, or, if the daemon died in there, at its next start. That none
// is left by any other migration is checked at the end of every test (noKeyIn).
func TestARelayConfigurationThatNobodyTakesIsRemoved(t *testing.T) {
	wait := relayWait
	relayWait = 500 * time.Millisecond
	t.Cleanup(func() { relayWait = wait })
	for name, command := range map[string][]string{"it ends": {"false"}, "it hangs": {"sleep", "60"}} {
		t.Run(name, func(t *testing.T) {
			path, err := exec.LookPath(command[0])
			if err != nil {
				t.Fatal(err)
			}
			h := newHostWith(t, certtest.NewCA(t), func(c *Config) {
				// The configuration's name comes after it: an argument of sh.
				c.Migration.Relay = []string{"/bin/sh", "-c", strings.Join(append([]string{path}, command[1:]...), " ")}
			})
			r := ref(unique("m"), unique("machine"), 2)
			h.create(t, r, target, spec("", guestVolume(t)))
			req := &machinev1alpha1.PrepareMigrationRequest{Ref: r, AttemptId: unique("attempt")}
			if _, err := h.client.PrepareMigration(t.Context(), req); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "starting the relay") {
				t.Fatalf("PrepareMigration: %v, want UNAVAILABLE", err)
			}
			noKeyIn(t, h.cfg.StateDir)
		})
	}

	h := newHost(t, certtest.NewCA(t))
	r := ref(unique("m"), unique("machine"), 2)
	h.create(t, r, target, spec("", guestVolume(t)))
	dir := filepath.Join(h.cfg.StateDir, "vm", r.Id)
	if err := migration.WriteRelayConfig(dir, migration.RelayConfig{TLS: migration.TLS{Key: "PRIVATE KEY"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".tmp-relay.json-1"), []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	noKeyIn(t, h.cfg.StateDir)
}

// TestLiveMigrationNeedsThePinnedVMM: the paused receive is implemented
// for one cloud-hypervisor version; a host running another keeps offline
// migration only (design spec #62).
func TestLiveMigrationNeedsThePinnedVMM(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	if caps := h.srv.Capabilities(); caps[CapabilityLiveMigration] != "true" {
		t.Fatalf("the pinned VMM's capabilities: %v", caps)
	}
	h.srv.vmmVersion = "cloud-hypervisor v56.0.0"
	if caps := h.srv.Capabilities(); caps[CapabilityLiveMigration] != "false" || caps[CapabilityMigrationGroup] != "" {
		t.Fatalf("another VMM's capabilities: %v, want live-migration false and no group", caps)
	}
	src, dst := ref(unique("m"), unique("machine"), 1), ref(unique("m"), unique("machine"), 2)
	h.create(t, src, active, spec(""))
	h.create(t, dst, target, spec(""))
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: dst, AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), PinnedVMM) {
		t.Fatalf("PrepareMigration with another VMM: %v, want UNSUPPORTED naming %s", err, PinnedVMM)
	}
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: src, TargetEndpoint: "ch-migrate://127.0.0.1:1/x", AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported {
		t.Fatalf("Migrate with another VMM: %v, want UNSUPPORTED", err)
	}
}
