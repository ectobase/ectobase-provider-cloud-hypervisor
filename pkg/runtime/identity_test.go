// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"strings"
	"testing"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/version"
)

func TestGetInfo(t *testing.T) {
	live, off := newHost(t, certtest.NewCA(t)), newHost(t, nil)
	var groups []string
	for _, tt := range []struct {
		h    *host
		live string
	}{{live, "true"}, {off, ""}} {
		info, err := identityv1alpha1.NewIdentityClient(tt.h.conn).GetInfo(t.Context(), &identityv1alpha1.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		caps := info.GetCapabilities()
		if info.GetProvider() != version.Provider || info.GetContractVersion() != "v1alpha1" ||
			caps[CapabilityLiveMigration] != tt.live || caps[CapabilityDeviceKinds] != "DEVICE_KIND_TAP,DEVICE_KIND_VHOST_USER" || len(caps[CapabilityMigrationGroup]) != 64 {
			t.Fatalf("GetInfo = %v", info)
		}
		groups = append(groups, caps[CapabilityMigrationGroup])
		probe, err := identityv1alpha1.NewIdentityClient(tt.h.conn).Probe(t.Context(), &identityv1alpha1.ProbeRequest{})
		if err != nil || !probe.GetReady() {
			t.Fatalf("Probe = %v, %v", probe, err)
		}
	}
	if groups[0] != groups[1] {
		t.Fatal("two providers of one host report different migration groups")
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
	g := MigrationGroup(cpu, "cloud-hypervisor v55.0.0", []byte("fw"))
	if len(g) != 64 {
		t.Fatalf("group %q", g)
	}
	for _, other := range []string{
		MigrationGroup(cpu, "cloud-hypervisor v56.0.0", []byte("fw")),
		MigrationGroup(cpu, "cloud-hypervisor v55.0.0", []byte("fw2")),
		MigrationGroup(strings.Replace(cpu, "avx2,", "", 1), "cloud-hypervisor v55.0.0", []byte("fw")),
	} {
		if other == g {
			t.Fatal("a difference did not split the group")
		}
	}
	if _, err := cpuIdentity(strings.NewReader("")); err == nil {
		t.Fatal("an empty cpuinfo was accepted")
	}
}
