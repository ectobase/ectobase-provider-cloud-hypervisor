// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"testing"
	"time"

	"github.com/ectobase/ectobase/eri/conformance"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/eritest"
)

// TestConformance runs core's MachineRuntime suite against two providers
// on this host. Source and Target are distinct hosts (Decision 39): each
// has its own state directory, unit prefix and slice, relay listener and
// relay units, and certificate of the one CA. The machines boot the
// firmware alone (no disk): the power button does nothing there, so
// POWER_OFF stops them after the 3 s graceful timeout, and nothing ejects
// a hot-unplugged device, so a running machine's Detach stays UNAVAILABLE
// (GuestReleasesDevices false: the suite accepts that for its whole
// Eventually bound; TestDetachWaitsForTheGuest covers the eject).
func TestConformance(t *testing.T) {
	ca := certtest.NewCA(t)
	src, dst := newHost(t, ca), newHost(t, ca)
	conformance.MachineRuntime(t, conformance.MachineFixture{
		// The source's clients outlive its restart (liveConn).
		Source: eritest.Dialer(liveConn{src}),
		Target: eritest.Dialer(dst.conn),
		// Restarted under the whole test: a row's cleanups would stop it.
		Restart: func(*testing.T) { src.restart(t) },
		LoseExecution: func(t *testing.T, id string) {
			if err := dst.cfg.Launcher.Kill(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		},
		NewInterface: func(t *testing.T, name string) *machinev1alpha1.Interface {
			return tapInterface(name)
		},
		Eventually:       60 * time.Second,
		MigrationTimeout: 2 * time.Minute,
	})
}
