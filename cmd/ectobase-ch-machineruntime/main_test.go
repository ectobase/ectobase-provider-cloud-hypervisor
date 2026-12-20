// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// fakeRelay writes an executable named ectobase-ch-relay into dir.
func fakeRelay(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "ectobase-ch-relay")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// besideThisBinary makes the daemon's executable one in dir.
func besideThisBinary(t *testing.T, dir string) {
	t.Helper()
	old := executable
	executable = func() (string, error) { return filepath.Join(dir, "ectobase-ch-machineruntime"), nil }
	t.Cleanup(func() { executable = old })
}

func TestParseFlags(t *testing.T) {
	env := chtest.Require(t)
	c, err := parseFlags([]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration"})
	if err != nil {
		t.Fatal(err)
	}
	if c.endpoint != defaultEndpoint || c.runtime.StateDir != defaultStateDir || c.runtime.GracefulStopTimeout != 60*time.Second ||
		c.systemd.Prefix != "ectobase-vm-" || c.systemd.Slice != "ectobase-vms.slice" || c.systemd.User || c.systemd.Private {
		t.Fatalf("defaults: %+v", c)
	}
	if c.runtime.ScratchDir != "" {
		t.Fatalf("--scratch-dir defaults to %q, want the runtime's default (<state-dir>/scratch)", c.runtime.ScratchDir)
	}
	if c, err := parseFlags([]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration", "--scratch-dir=/srv/scratch"}); err != nil || c.runtime.ScratchDir != "/srv/scratch" {
		t.Fatalf("--scratch-dir: %+v, %v", c, err)
	}
	if c.runtime.ScratchReserve != 0 {
		t.Fatalf("--scratch-reserve defaults to %d, want 0 (the runtime's default)", c.runtime.ScratchReserve)
	}
	if c, err := parseFlags([]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration", "--scratch-reserve=1073741824"}); err != nil || c.runtime.ScratchReserve != 1<<30 {
		t.Fatalf("--scratch-reserve: %+v, %v", c, err)
	}
	if c, err := parseFlags([]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration", "--systemd-private"}); err != nil || !c.systemd.Private {
		t.Fatalf("--systemd-private: %+v, %v", c, err)
	}
	if c.runtime.NoSandbox || len(c.runtime.WritablePaths) != 0 {
		t.Fatalf("sandbox defaults: %+v", c.runtime)
	}
	if c, err := parseFlags([]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration", "--vm-writable-paths=/srv/disks,/data", "--no-sandbox"}); err != nil || !slices.Equal(c.runtime.WritablePaths, []string{"/srv/disks", "/data"}) || !c.runtime.NoSandbox {
		t.Fatalf("--vm-writable-paths, --no-sandbox: %+v, %v", c, err)
	}

	// The relay defaults to ectobase-ch-relay next to the daemon.
	bin := t.TempDir()
	besideThisBinary(t, bin)
	live := []string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration=false",
		"--migration-listen=:7461", "--migration-advertise=h:7461", "--migration-ca=/ca", "--migration-cert=/c", "--migration-key=/k"}
	if _, err := parseFlags(live); err == nil || !strings.Contains(err.Error(), "--relay") {
		t.Fatalf("parseFlags without a relay binary: %v, want a --relay error", err)
	}
	relay := fakeRelay(t, bin)
	if c, err = parseFlags(live); err != nil || len(c.relay) != 1 || c.relay[0] != relay {
		t.Fatalf("parseFlags: relay %v, %v; want [%s]", c.relay, err, relay)
	}
	if c, err = parseFlags(append(live, "--relay="+env.CloudHypervisor)); err != nil || c.relay[0] != env.CloudHypervisor {
		t.Fatalf("parseFlags --relay: %v, %v", c.relay, err)
	}

	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration"}, "--firmware is required"},
		{[]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration=false"}, "is required unless --disable-live-migration"},
		// Live migration is off by default: migration flags without
		// --disable-live-migration=false are a mistake, not a silent no.
		{[]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--migration-listen=:7461"}, "live migration is disabled"},
		{append(live, "--live-migration-min-uptime=-1s"), "negative"},
		{[]string{"--firmware=/fw", "--cloud-hypervisor=/nonexistent/ch", "--disable-live-migration"}, "--cloud-hypervisor"},
		{[]string{"--firmware=/fw", "--endpoint=tcp://x", "--disable-live-migration"}, "must be a unix socket"},
		{[]string{"--firmware=/fw", "--state-dir=rel", "--disable-live-migration"}, "must be absolute"},
		{[]string{"--firmware=/fw", "--scratch-dir=rel", "--disable-live-migration"}, "--scratch-dir"},
		{[]string{"--firmware=/fw", "--vm-writable-paths=/a,rel", "--disable-live-migration"}, "vm-writable-paths"},
		{append(live, "--relay=rel/ectobase-ch-relay"), "--relay"},
		{append(live, "--relay=/nonexistent/ectobase-ch-relay"), "--relay"},
		{append(live, "--log-level=loud"), "log-level"},
		{[]string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration", "--systemd-user", "--systemd-private"}, "mutually exclusive"},
	} {
		if _, err := parseFlags(tt.args); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("parseFlags(%v): %v, want %q", tt.args, err, tt.want)
		}
	}
}

func TestRun(t *testing.T) {
	env := chtest.Require(t)
	chtest.RequireSystemd(t)
	dir := chtest.ShortDir(t, "cmd-")
	h := certtest.NewCA(t).Host(t, "host")
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	tag := hex.EncodeToString(b)
	endpoint := "unix://" + filepath.Join(dir, "eri", "machine.sock")
	c, err := parseFlags([]string{
		"--endpoint=" + endpoint, "--state-dir=" + filepath.Join(dir, "state"),
		"--firmware=" + env.Firmware, "--cloud-hypervisor=" + env.CloudHypervisor,
		"--systemd-user", "--unit-prefix=ectobase-cmdtest-" + tag + "-", "--slice=" + chtest.UserSlice(t),
		"--disable-live-migration=false", "--migration-listen=127.0.0.1:0", "--migration-advertise=127.0.0.1:1",
		"--migration-ca=" + h.CA, "--migration-cert=" + h.Cert, "--migration-key=" + h.Key,
		"--relay=" + fakeRelay(t, dir),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, c, slog.New(slog.DiscardHandler)) }()
	var info *identityv1alpha1.GetInfoResponse
	deadline := time.Now().Add(10 * time.Second)
	for {
		if conn, err := socket.Dial(endpoint); err == nil {
			info, err = identityv1alpha1.NewIdentityClient(conn).GetInfo(ctx, &identityv1alpha1.GetInfoRequest{})
			_ = conn.Close()
			if err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the MachineRuntime does not answer")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if info.GetCapabilities()["eri.ectobase.dev/live-migration"] != "true" {
		t.Fatalf("GetInfo = %v", info)
	}
	// A second daemon on the endpoint is refused, the first serves on.
	second := *c
	second.runtime.StateDir = filepath.Join(dir, "other")
	if err := run(ctx, &second, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "served by another process") {
		t.Fatalf("a second daemon on the endpoint: %v, want a refusal", err)
	}
	fi, err := os.Stat(strings.TrimPrefix(endpoint, "unix://"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the ERI socket: %v, %v; want mode 0600", fi, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return")
	}
}

// roll-forward records complete-acked for a migration stuck after
// Complete, in the state directory it names.
func TestRollForwardCommand(t *testing.T) {
	state := t.TempDir()
	store, err := vmstate.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSubjects(map[string]subject.SubjectState{}); err != nil {
		t.Fatal(err)
	}
	rec := &vmstate.Record{Ref: vmstate.Ref{ID: "m1", MachineID: "machine", Epoch: 1}, Mode: subject.Active,
		Migration: &vmstate.Migration{Phase: "MIGRATION_PHASE_RUNNING", TargetEndpoint: "ch-migrate://h:1/t"}}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	if code := runMain([]string{"roll-forward", "--state-dir=" + state, "m1"}); code == 0 {
		t.Fatal("roll-forward without complete-forwarded succeeded")
	}
	if err := os.WriteFile(filepath.Join(store.Dir("m1"), migration.ForwardedFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runMain([]string{"roll-forward", "--state-dir=" + state, "m1"}); code != 0 {
		t.Fatalf("roll-forward: exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(store.Dir("m1"), migration.AckedFile)); err != nil {
		t.Fatalf("complete-acked: %v", err)
	}
	if code := runMain([]string{"roll-forward", "--state-dir=" + state}); code != 2 {
		t.Fatalf("roll-forward without an id: exit %d, want 2", code)
	}
}

// --help names every flag, with its help and default, and the
// roll-forward subcommand.
func TestHelp(t *testing.T) {
	help := helpText()
	fs, _ := newFlagSet()
	n := 0
	fs.VisitAll(func(f *flag.Flag) {
		n++
		if !strings.Contains(help, "-"+f.Name) || !strings.Contains(help, strings.SplitN(f.Usage, ".", 2)[0]) {
			t.Errorf("--help lacks --%s (%q)", f.Name, f.Usage)
		}
	})
	if n < 19 || !strings.Contains(help, "roll-forward") {
		t.Fatalf("--help (%d flags):\n%s", n, help)
	}
	if code := runMain([]string{"--help"}); code != 0 {
		t.Fatalf("--help: exit %d", code)
	}
}
