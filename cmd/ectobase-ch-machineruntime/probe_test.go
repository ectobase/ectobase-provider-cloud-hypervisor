// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
)

// fakeIdentity answers Probe with ready.
type fakeIdentity struct {
	identityv1alpha1.UnimplementedIdentityServer
	ready bool
}

func (f fakeIdentity) Probe(context.Context, *identityv1alpha1.ProbeRequest) (*identityv1alpha1.ProbeResponse, error) {
	return &identityv1alpha1.ProbeResponse{Ready: f.ready}, nil
}

// serveIdentity serves an Identity that answers Probe with ready, and
// returns its endpoint.
func serveIdentity(t *testing.T, ready bool) string {
	t.Helper()
	endpoint := "unix://" + filepath.Join(chtest.ShortDir(t, "probe-"), "m.sock")
	ln, err := socket.Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	identityv1alpha1.RegisterIdentityServer(g, fakeIdentity{ready: ready})
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	return endpoint
}

func TestProbe(t *testing.T) {
	ready, notReady := serveIdentity(t, true), serveIdentity(t, false)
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
		{[]string{"--endpoint=" + gone, "--timeout=1s"}, 1},
		{[]string{"--endpoint=tcp://x"}, 2},
	} {
		if got := runMain(append([]string{"probe"}, tt.args...)); got != tt.want {
			t.Errorf("probe %v = %d, want %d", tt.args, got, tt.want)
		}
	}
}
