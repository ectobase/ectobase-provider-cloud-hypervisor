// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
)

// fakeIdentity answers GetInfo, and Probe with ready; a stuck one never
// answers Probe (a daemon whose systemd manager hangs).
type fakeIdentity struct {
	identityv1alpha1.UnimplementedIdentityServer
	ready, stuck bool
}

func (f fakeIdentity) GetInfo(context.Context, *identityv1alpha1.GetInfoRequest) (*identityv1alpha1.GetInfoResponse, error) {
	return &identityv1alpha1.GetInfoResponse{}, nil
}

func (f fakeIdentity) Probe(ctx context.Context, _ *identityv1alpha1.ProbeRequest) (*identityv1alpha1.ProbeResponse, error) {
	if f.stuck {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &identityv1alpha1.ProbeResponse{Ready: f.ready}, nil
}

// serveIdentity serves f and returns its endpoint.
func serveIdentity(t *testing.T, f fakeIdentity) string {
	t.Helper()
	endpoint := "unix://" + filepath.Join(chtest.ShortDir(t, "probe-"), "m.sock")
	ln, err := socket.Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	identityv1alpha1.RegisterIdentityServer(g, f)
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	return endpoint
}

func TestProbe(t *testing.T) {
	ready, notReady := serveIdentity(t, fakeIdentity{ready: true}), serveIdentity(t, fakeIdentity{})
	stuck := serveIdentity(t, fakeIdentity{stuck: true})
	gone := "unix://" + filepath.Join(chtest.ShortDir(t, "probe-"), "gone.sock")
	for _, tt := range []struct {
		args []string
		want int
	}{
		{[]string{"--endpoint=" + ready}, 0},
		{[]string{"--endpoint=" + ready, "--ready"}, 0},
		// Alive: the daemon answers, ready or not.
		{[]string{"--endpoint=" + notReady}, 0},
		{[]string{"--endpoint=" + notReady, "--ready"}, 1},
		// Liveness does not ask the backend: a daemon whose systemd
		// manager hangs is alive (and not ready).
		{[]string{"--endpoint=" + stuck, "--timeout=1s"}, 0},
		{[]string{"--endpoint=" + stuck, "--ready", "--timeout=1s"}, 1},
		{[]string{"--endpoint=" + gone, "--timeout=1s"}, 1},
		{[]string{"--endpoint=tcp://x"}, 2},
	} {
		start := time.Now()
		if got := runMain(append([]string{"probe"}, tt.args...)); got != tt.want {
			t.Errorf("probe %v = %d, want %d", tt.args, got, tt.want)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("probe %v took %v", tt.args, d)
		}
	}
}
