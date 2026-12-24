// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// TestDeleteBarsTheID: once DeleteMachine answered, no CreateMachine or
// PrepareMigration of the id makes a machine, however late it comes, whether
// this host ever had one and whatever machine_id the two name. This provider
// keeps to it over a restart too, which the ERI does not ask for.
func TestDeleteBarsTheID(t *testing.T) {
	const id, mid = "m-1", "machine-1"
	for _, tt := range []struct {
		name    string
		created bool   // whether the machine is there when the delete comes
		deleted string // the machine_id the delete names
	}{
		{name: "never created", deleted: mid},
		{name: "never created, no machine_id", deleted: ""},
		{name: "never created, another machine_id", deleted: "machine-2"},
		{name: "created", created: true, deleted: mid},
		{name: "created, no machine_id", created: true, deleted: ""},
		{name: "created, another machine_id", created: true, deleted: "machine-2"},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %t", tt.name, restart), func(t *testing.T) {
				dir, units := chtest.ShortDir(t, "del-"), newFakeLauncher()
				s := newWithoutVMM(t, dir, units)
				defer func() { s.Close() }()
				create := func(mid string) error {
					_, err := s.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: ref(id, mid, 2), Mode: target, Spec: spec("")})
					return err
				}
				if tt.created {
					if err := create(mid); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: ref(id, tt.deleted, 2)}); err != nil {
					t.Fatal(err)
				}
				if restart {
					s.Close()
					s = newWithoutVMM(t, dir, units)
				}
				for _, mid := range []string{mid, "machine-3"} {
					if err := create(mid); eristatus.Reason(err) != eristatus.ReasonConflict {
						t.Errorf("a late CreateMachine for %s: %v, want CONFLICT", mid, err)
					}
					if _, err := s.PrepareMigration(t.Context(), &machinev1alpha1.PrepareMigrationRequest{Ref: ref(id, mid, 2), AttemptId: "attempt-1"}); status.Code(err) != codes.NotFound {
						t.Errorf("a late PrepareMigration for %s: %v, want NOT_FOUND", mid, err)
					}
				}
				if ids, err := s.store.IDs(); err != nil || len(ids) != 0 {
					t.Errorf("machines on disk: %v, %v, want none", ids, err)
				}
				if len(units.units) != 0 {
					t.Errorf("units left: %v", units.units)
				}
			})
		}
	}
}

// TestDeleteOfASupersededMachine: its late CreateMachine is stale, as it was
// before the delete.
func TestDeleteOfASupersededMachine(t *testing.T) {
	s := newWithoutVMM(t, chtest.ShortDir(t, "del-"), newFakeLauncher())
	defer s.Close()
	// The fake launcher starts no VMM: the active holder is acquired by hand.
	if err := s.tracker.Acquire("machine-1", "m-2", 2, subject.Active); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: ref("m-1", "machine-1", 1)}); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: ref("m-1", "machine-1", 1), Mode: target, Spec: spec("")})
	if eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Errorf("a late CreateMachine of the superseded machine: %v, want STALE_EPOCH", err)
	}
}

// newWithoutVMM starts a server on dir whose cloud-hypervisor only tells its
// version.
func newWithoutVMM(t *testing.T, dir string, units launcher.Launcher) *Server {
	t.Helper()
	ch, fw := filepath.Join(dir, "ch"), filepath.Join(dir, "fw")
	if err := os.WriteFile(ch, []byte("#!/bin/sh\necho "+PinnedVMM+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(t.Context(), Config{StateDir: filepath.Join(dir, "s"), CloudHypervisor: ch, Firmware: fw, Launcher: units})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
