// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// running starts a machine on h and returns its ref.
func running(t *testing.T, h *host) *machinev1alpha1.MachineRef {
	t.Helper()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	return r
}

// stillRuns fails the test unless machine id's VMM still runs.
func stillRuns(t *testing.T, h *host, id string) {
	t.Helper()
	if st, err := h.cfg.Launcher.Status(t.Context(), id); err != nil || st.State != launcher.Running {
		t.Fatalf("machine %s's VMM: %+v, %v; want it running", id, st, err)
	}
}

// elsewhere is h's config on another state directory.
func elsewhere(t *testing.T, h *host) Config {
	t.Helper()
	cfg := h.cfg
	cfg.StateDir, cfg.ScratchDir = chtest.ShortDir(t, "ch-"), ""
	return cfg
}

// Every unit carries the state directory of the daemon that started it.
func TestUnitsAreStamped(t *testing.T) {
	h := newHost(t, nil)
	r := running(t, h)
	if st, err := h.cfg.Launcher.Status(t.Context(), r.Id); err != nil || st.Stamp != h.cfg.StateDir {
		t.Fatalf("the unit: %+v, %v; want the stamp %s", st, err, h.cfg.StateDir)
	}
}

// A state directory without node.json, while units of this prefix and
// slice run, is not this host's state (a changed, emptied or unmounted
// --state-dir): the daemon refuses to start, and kills nothing.
func TestAStateDirWithoutNodeJSONWhileUnitsRunIsRefused(t *testing.T) {
	h := newHost(t, nil)
	r := running(t, h)
	_, err := New(t.Context(), elsewhere(t, h))
	if err == nil || !strings.Contains(err.Error(), "node.json") {
		t.Fatalf("New on an empty state directory while units run: %v, want a refusal", err)
	}
	stillRuns(t, h, r.Id)

	// The same directory, emptied.
	h.grpc.Stop()
	h.srv.Close()
	if err := os.Remove(filepath.Join(h.cfg.StateDir, "node.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), h.cfg); err == nil || !strings.Contains(err.Error(), "node.json") {
		t.Fatalf("New on a state directory that lost node.json: %v, want a refusal", err)
	}
	stillRuns(t, h, r.Id)
}

// A daemon kills only the units without a record that carry its own
// stamp: another state directory's are left running.
func TestAdoptLeavesAnotherStateDirsUnits(t *testing.T) {
	h := newHost(t, nil)
	r := running(t, h)
	cfg := elsewhere(t, h)
	store, err := vmstate.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSubjects(map[string]subject.SubjectState{}); err != nil {
		t.Fatal(err)
	}
	other, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
	stillRuns(t, h, r.Id)
}

// One daemon per state directory: a second is refused.
func TestTheStateDirIsLocked(t *testing.T) {
	h := newHost(t, nil)
	if _, err := New(t.Context(), h.cfg); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("a second New on the state directory: %v, want a refusal", err)
	}
	// Closed, the server lets go of it.
	h.restart(t)
}
