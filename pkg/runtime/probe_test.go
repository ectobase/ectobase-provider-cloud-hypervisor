// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// blockedLauncher is a systemd manager that does not answer: List blocks
// until release is closed, whatever its context says. calls counts its
// calls of List.
type blockedLauncher struct {
	launcher.Launcher
	release chan struct{}
	calls   *atomic.Int32
}

func (b blockedLauncher) List(context.Context) ([]launcher.Unit, error) {
	b.calls.Add(1)
	<-b.release
	return nil, nil
}

// A Probe whose launcher does not answer reports not ready within the
// readiness deadline, without an error: the readiness probe sees "not
// ready", not a timeout. Repeated probes share the one stuck check, so
// neither List calls nor goroutines pile up, and the next probe after it
// returns is ready.
func TestProbeOfABlockedLauncherIsNotReadyWithinTheDeadline(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	i := newIdentity(&Server{cfg: Config{Launcher: blockedLauncher{release: release, calls: &calls}}})
	if i.readyDeadline != ProbeReadyDeadline || ProbeReadyDeadline != 2*time.Second {
		t.Fatalf("the readiness deadline is %v, want 2s (below the chart's 4s --timeout)", i.readyDeadline)
	}
	i.readyDeadline = 100 * time.Millisecond

	probe := func() *identityv1alpha1.ProbeResponse {
		t.Helper()
		// The client's deadline, as the chart's --timeout=4s.
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		start := time.Now()
		resp, err := i.Probe(ctx, &identityv1alpha1.ProbeRequest{})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Probe took %v, want about the 100ms deadline", d)
		}
		return resp
	}
	resp := probe()
	if resp.GetReady() {
		t.Fatal("a blocked launcher is ready")
	}
	// Not ready, the answer still names the process (identity.proto).
	if resp.GetInstanceId() == "" || resp.GetInstanceId() != i.instanceID {
		t.Fatalf("instance_id of a Probe that is not ready: %q, want %q", resp.GetInstanceId(), i.instanceID)
	}
	before := runtime.NumGoroutine()
	for range 20 {
		if probe().GetReady() {
			t.Fatal("a blocked launcher is ready")
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("21 probes of a blocked launcher made %d List calls, want 1", n)
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines grew from %d to %d over 20 probes", before, after)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for !probe().GetReady() {
		if time.Now().After(deadline) {
			t.Fatal("still not ready after the launcher answered")
		}
	}
}
