// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ectobase/ectobase/eri/eristatus"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// fakeLauncher runs nothing: it keeps its units' states in memory, and
// logs the calls. freezeErr fails Freeze; inert makes Freeze succeed
// without freezing (a manager whose freezer does nothing).
type fakeLauncher struct {
	launcher.Launcher // unused methods panic
	freezeErr         error
	inert             bool

	mu    sync.Mutex
	units map[string]*launcher.Status
	specs map[string]launcher.Spec
	calls []string
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{units: map[string]*launcher.Status{}, specs: map[string]launcher.Spec{}}
}

func (f *fakeLauncher) log(call, id string) { f.calls = append(f.calls, call+" "+id) }

func (f *fakeLauncher) Start(_ context.Context, id string, spec launcher.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("start", id)
	if _, ok := f.units[id]; ok {
		return launcher.ErrExists
	}
	f.units[id], f.specs[id] = &launcher.Status{State: launcher.Running}, spec
	return nil
}

func (f *fakeLauncher) Kill(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("kill", id)
	delete(f.units, id)
	return nil
}

func (f *fakeLauncher) Stop(ctx context.Context, id string) error { return f.Kill(ctx, id) }

func (f *fakeLauncher) Freeze(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("freeze", id)
	u, ok := f.units[id]
	switch {
	case !ok:
		return errors.New("no such unit")
	case f.freezeErr != nil:
		return f.freezeErr
	}
	u.Frozen = !f.inert
	return nil
}

func (f *fakeLauncher) Thaw(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("thaw", id)
	if u, ok := f.units[id]; ok {
		u.Frozen = false
	}
	return nil
}

func (f *fakeLauncher) Status(_ context.Context, id string) (launcher.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.units[id]; ok {
		return *u, nil
	}
	return launcher.Status{}, nil
}

func (f *fakeLauncher) List(context.Context) ([]launcher.Unit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var units []launcher.Unit
	for id := range f.units {
		units = append(units, launcher.Unit{ID: id, Stamp: f.specs[id].Stamp})
	}
	slices.SortFunc(units, func(a, b launcher.Unit) int { return strings.Compare(a.ID, b.ID) })
	return units, nil
}

func TestCheckFreezer(t *testing.T) {
	const ch = "/nix/store/x-cloud-hypervisor/bin/cloud-hypervisor"
	for _, tt := range []struct {
		name  string
		l     *fakeLauncher
		fails string // a part of the error, "" for none
	}{
		{name: "it works", l: newFakeLauncher()},
		{name: "Freeze fails", l: &fakeLauncher{freezeErr: errors.New("cgroup v1 has no freezer here")}, fails: "cgroup v1 has no freezer here"},
		{name: "Freeze has no effect", l: &fakeLauncher{inert: true}, fails: "not frozen"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.l.units == nil {
				tt.l.units, tt.l.specs = map[string]*launcher.Status{}, map[string]launcher.Spec{}
			}
			dir := t.TempDir()
			err := checkFreezer(t.Context(), tt.l, ch, dir, nil)
			switch {
			case tt.fails == "" && err != nil:
				t.Fatalf("checkFreezer: %v", err)
			case tt.fails != "" && (err == nil || !strings.Contains(err.Error(), tt.fails)):
				t.Fatalf("checkFreezer: %v, want an error naming %q", err, tt.fails)
			}
			// It ran a VMM without a VM in its own unit, in dir.
			spec, ok := tt.l.specs[launcher.FreezerCheckID]
			if !ok || len(spec.Argv) == 0 || spec.Argv[0] != ch || spec.Dir != dir {
				t.Fatalf("the check unit's spec: %+v (started: %v)", spec, ok)
			}
			// Nothing is left, and a frozen unit was thawed before its end.
			if ids, _ := tt.l.List(t.Context()); len(ids) != 0 {
				t.Fatalf("units left: %v", ids)
			}
			if got := tt.l.calls[len(tt.l.calls)-1]; got != "kill "+launcher.FreezerCheckID {
				t.Fatalf("the last call %q, want the check unit's kill (calls %v)", got, tt.l.calls)
			}
			if tt.fails == "" && !slices.Contains(tt.l.calls, "thaw "+launcher.FreezerCheckID) {
				t.Fatalf("no thaw (calls %v)", tt.l.calls)
			}
		})
	}
}

// noFreezer is a launcher whose Freeze fails, as on a host whose cgroup
// freezer does not work.
type noFreezer struct{ launcher.Launcher }

func (noFreezer) Freeze(context.Context, string) error {
	return errors.New("the cgroup freezer is not available")
}

// TestLiveMigrationNeedsTheFreezer: a host whose launcher cannot freeze
// does not live-migrate: Identity says so and leaves out the migration
// group, and PrepareMigration and Migrate are UNSUPPORTED. With a working
// freezer the same host live-migrates, and the check leaves no unit.
func TestLiveMigrationNeedsTheFreezer(t *testing.T) {
	h := newHost(t, certtest.NewCA(t))
	ctx := t.Context()
	info := func() map[string]string {
		t.Helper()
		resp, err := identityv1alpha1.NewIdentityClient(h.conn).GetInfo(ctx, &identityv1alpha1.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetCapabilities()
	}
	if caps := info(); caps[CapabilityLiveMigration] != "true" || caps[CapabilityMigrationGroup] == "" {
		t.Fatalf("with a working freezer: %v (%s)", caps, h.srv.freezerProblem())
	}
	if ids, err := h.cfg.Launcher.List(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("the units after the freezer check: %v, %v", ids, err)
	}

	real := h.cfg.Launcher
	h.cfg.Launcher = noFreezer{real}
	h.restart(t)
	caps := info()
	if caps[CapabilityLiveMigration] != "false" {
		t.Fatalf("live-migration without a freezer: %q, want \"false\"", caps[CapabilityLiveMigration])
	}
	if group, ok := caps[CapabilityMigrationGroup]; ok {
		t.Fatalf("a host without a freezer reports the migration group %q", group)
	}
	src, dst := ref(unique("m"), unique("machine"), 1), ref(unique("m"), unique("machine"), 2)
	h.create(t, src, active, spec(""))
	h.create(t, dst, target, spec(""))
	if _, err := h.client.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: dst, AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), "freez") {
		t.Fatalf("PrepareMigration without a freezer: %v, want UNSUPPORTED naming the freezer", err)
	}
	if _, err := h.client.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: src, TargetEndpoint: "ch-relay://127.0.0.1:1/x", AttemptId: unique("attempt")}); eristatus.Reason(err) != eristatus.ReasonUnsupported || !strings.Contains(err.Error(), "freez") {
		t.Fatalf("Migrate without a freezer: %v, want UNSUPPORTED naming the freezer", err)
	}
	if ids, err := real.List(ctx); err != nil || slices.Contains(launcher.IDs(ids), launcher.FreezerCheckID) {
		t.Fatalf("the units after a failed freezer check: %v, %v", ids, err)
	}
}

// laterFreezer is a launcher whose Freeze fails until works is set.
type laterFreezer struct {
	launcher.Launcher
	works atomic.Bool
}

func (l *laterFreezer) Freeze(ctx context.Context, id string) error {
	if !l.works.Load() {
		return errors.New("the cgroup freezer is not available yet")
	}
	return l.Launcher.Freeze(ctx, id)
}

// TestTheFreezerCheckIsRetried: a freezer check that failed at startup is
// retried in the background; once one succeeds, live migration is
// advertised and allowed, without a restart.
func TestTheFreezerCheckIsRetried(t *testing.T) {
	old := freezerRetry
	freezerRetry = 200 * time.Millisecond
	t.Cleanup(func() { freezerRetry = old })
	h := newHost(t, certtest.NewCA(t))
	l := &laterFreezer{Launcher: h.cfg.Launcher}
	h.cfg.Launcher = l
	h.restart(t)
	info := func() map[string]string {
		t.Helper()
		resp, err := identityv1alpha1.NewIdentityClient(h.conn).GetInfo(t.Context(), &identityv1alpha1.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetCapabilities()
	}
	if caps := info(); caps[CapabilityLiveMigration] != "false" {
		t.Fatalf("before the freezer works: %v", caps)
	}
	l.works.Store(true)
	deadline := time.Now().Add(30 * time.Second)
	for {
		caps := info()
		if caps[CapabilityLiveMigration] == "true" && caps[CapabilityMigrationGroup] != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live migration never advertised once the freezer worked: %v", caps)
		}
		time.Sleep(100 * time.Millisecond)
	}
	dst := ref(unique("m"), unique("machine"), 2)
	h.create(t, dst, target, spec(""))
	if _, err := h.client.PrepareMigration(t.Context(), &machinev1alpha1.PrepareMigrationRequest{Ref: dst, AttemptId: unique("attempt")}); err != nil {
		t.Fatalf("PrepareMigration once the freezer works: %v", err)
	}
	if units, err := h.cfg.Launcher.List(t.Context()); err != nil || slices.Contains(launcher.IDs(units), launcher.FreezerCheckID) {
		t.Fatalf("the units after the retried check: %v, %v", units, err)
	}
}
