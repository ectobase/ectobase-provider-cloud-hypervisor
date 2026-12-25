// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/version"
)

func TestGetInfo(t *testing.T) {
	live, off := newHost(t, certtest.NewCA(t)), newHost(t, nil)
	for _, tt := range []struct {
		h *host
		// live is the live-migration capability; the migration group is
		// reported only with it.
		live string
	}{{live, "true"}, {off, ""}} {
		info, err := identityv1alpha1.NewIdentityClient(tt.h.conn).GetInfo(t.Context(), &identityv1alpha1.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		caps := info.GetCapabilities()
		if info.GetProvider() != version.Provider || info.GetContractVersion() != "v1alpha1" ||
			caps[CapabilityLiveMigration] != tt.live || caps[CapabilityDeviceKinds] != "DEVICE_KIND_TAP,DEVICE_KIND_VHOST_USER" {
			t.Fatalf("GetInfo = %v", info)
		}
		group, ok := caps[CapabilityMigrationGroup]
		switch {
		case tt.live != "" && len(group) != 64:
			t.Fatalf("the migration group of a live-migration host: %q", group)
		case tt.live == "" && ok:
			t.Fatalf("a host without live migration reports the migration group %q", group)
		}
		probe, err := identityv1alpha1.NewIdentityClient(tt.h.conn).Probe(t.Context(), &identityv1alpha1.ProbeRequest{})
		if err != nil || !probe.GetReady() {
			t.Fatalf("Probe = %v, %v", probe, err)
		}
	}
	// Two providers of one host are in one group.
	other := newHost(t, certtest.NewCA(t))
	if live.srv.Capabilities()[CapabilityMigrationGroup] != other.srv.Capabilities()[CapabilityMigrationGroup] {
		t.Fatal("two providers of one host report different migration groups")
	}
}

// A probe says which bundle of CAs the host's next migration uses, without a restart, and 0
// while it could use none.
func TestProbeNamesTheBundleOfCAs(t *testing.T) {
	number := filepath.Join(t.TempDir(), "number")
	h := newHostWith(t, certtest.NewCA(t), func(c *Config) { c.Migration.Files.Number = number })
	probe := func(want int64) {
		t.Helper()
		p, err := identityv1alpha1.NewIdentityClient(h.conn).Probe(t.Context(), &identityv1alpha1.ProbeRequest{})
		if err != nil || !p.GetReady() || p.GetTrustNumber() != want {
			t.Fatalf("Probe = %v, %v; want ready, with the number %d", p, err, want)
		}
	}
	probe(0)
	for _, n := range []int64{1766689000, 1766689001} {
		if err := os.WriteFile(number, []byte(strconv.FormatInt(n, 10)), 0o600); err != nil {
			t.Fatal(err)
		}
		probe(n)
	}
	if err := os.WriteFile(h.cfg.Migration.Files.CA, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	probe(0)
	if p, err := identityv1alpha1.NewIdentityClient(newHost(t, nil).conn).Probe(t.Context(), &identityv1alpha1.ProbeRequest{}); err != nil || p.GetTrustNumber() != 0 {
		t.Fatalf("a host without live migration: %v, %v", p, err)
	}
}

// instanceID is the instance_id h's endpoint reports, the same in GetInfo
// and Probe.
func (h *host) instanceID(t *testing.T) string {
	t.Helper()
	c := identityv1alpha1.NewIdentityClient(h.conn)
	info, err := c.GetInfo(t.Context(), &identityv1alpha1.GetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	probe, err := c.Probe(t.Context(), &identityv1alpha1.ProbeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.GetInstanceId() == "" || probe.GetInstanceId() != info.GetInstanceId() {
		t.Fatalf("instance_id: GetInfo %q, Probe %q; want one, not empty", info.GetInstanceId(), probe.GetInstanceId())
	}
	return info.GetInstanceId()
}

// The instance_id names one process: every start has another, and none is
// in the state directory, where a later process could take it for its own.
func TestInstanceIDIsNeverStored(t *testing.T) {
	h := newHost(t, nil)
	h.create(t, ref(unique("m"), unique("machine"), 1), active, spec(""))
	first := h.instanceID(t)
	h.restart(t)
	second := h.instanceID(t)
	if first == second {
		t.Fatalf("a restart kept the instance_id %q", first)
	}
	if err := filepath.WalkDir(h.cfg.StateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, id := range []string{first, second} {
			if bytes.Contains(data, []byte(id)) {
				t.Errorf("%s holds the instance_id %q", path, id)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

const cpuinfo = `processor	: 0
vendor_id	: AuthenticAMD
cpu family	: 25
model		: 97
model name	: AMD Ryzen 9 7950X3D 16-Core Processor
stepping	: 2
flags		: sse2 fpu vme sse2 avx2

processor	: 1
vendor_id	: AuthenticAMD
flags		: other
`

func TestMigrationGroup(t *testing.T) {
	cpu, err := cpuIdentity(strings.NewReader(cpuinfo))
	if err != nil {
		t.Fatal(err)
	}
	if want := "vendor=AuthenticAMD\nfamily=25\nmodel=97\nstepping=2\nflags=avx2,fpu,sse2,vme\n"; cpu != want {
		t.Fatalf("cpuIdentity = %q, want %q", cpu, want)
	}
	g := MigrationGroup(cpu, "cloud-hypervisor v55.0.0", "2", []byte("fw"))
	if len(g) != 64 {
		t.Fatalf("group %q", g)
	}
	for _, other := range []string{
		MigrationGroup(cpu, "cloud-hypervisor v56.0.0", "2", []byte("fw")),
		MigrationGroup(cpu, "cloud-hypervisor v55.0.0", "2", []byte("fw2")),
		MigrationGroup(strings.Replace(cpu, "avx2,", "", 1), "cloud-hypervisor v55.0.0", "2", []byte("fw")),
		// Another relay protocol: the relays could not speak to each other.
		MigrationGroup(cpu, "cloud-hypervisor v55.0.0", "3", []byte("fw")),
	} {
		if other == g {
			t.Fatal("a difference did not split the group")
		}
	}
	if _, err := cpuIdentity(strings.NewReader("")); err == nil {
		t.Fatal("an empty cpuinfo was accepted")
	}
}

// The binary and the firmware are resolved through symlinks at startup:
// the migration group describes what the VMs run, though a link (a
// profile, a current-system path) moves on later.
func TestSymlinksAreResolvedAtStartup(t *testing.T) {
	h := newHost(t, nil)
	links := chtest.ShortDir(t, "links-")
	ch, fw := filepath.Join(links, "cloud-hypervisor"), filepath.Join(links, "CLOUDHV.fd")
	if err := os.Symlink(h.env.CloudHypervisor, ch); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(h.env.Firmware, fw); err != nil {
		t.Fatal(err)
	}
	h.cfg.CloudHypervisor, h.cfg.Firmware = ch, fw
	h.restart(t)
	wantCH, _ := filepath.EvalSymlinks(h.env.CloudHypervisor)
	wantFW, _ := filepath.EvalSymlinks(h.env.Firmware)
	if h.srv.cfg.CloudHypervisor != wantCH || h.srv.cfg.Firmware != wantFW {
		t.Fatalf("the server runs %s with %s; want %s with %s", h.srv.cfg.CloudHypervisor, h.srv.cfg.Firmware, wantCH, wantFW)
	}
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	if got, err := os.Readlink(filepath.Join(h.srv.store.Dir(r.Id), firmwareFile)); err != nil || got != wantFW {
		t.Fatalf("the machine's firmware link: %q, %v; want %s", got, err, wantFW)
	}
}
