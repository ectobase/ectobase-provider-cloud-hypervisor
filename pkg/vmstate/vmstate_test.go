// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vmstate

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"
)

func TestRecordRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load("m-1"); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("Load of no record: %v", err)
	}
	spec := &machinev1alpha1.MachineSpec{
		Resources: &machinev1alpha1.Resources{CpuMillis: 1500, MemoryBytes: 256 << 20},
		Power:     machinev1alpha1.Power_POWER_ON,
		UserData:  []byte("#cloud-config\n"),
		Hostname:  "web-1",
		Volumes: []*machinev1alpha1.Volume{{Name: "root", Device: &corev1alpha1.VolumeDevice{
			Kind: &corev1alpha1.VolumeDevice_VhostUserBlkSocket{VhostUserBlkSocket: "/run/x/vhost.sock"}}}},
	}
	r := &Record{Ref: Ref{ID: "m-1", MachineID: "web", Epoch: 2}, Mode: subject.MigrationTarget,
		Receive: &Receive{Endpoint: "ch-migrate://h:1/t", Expires: time.Unix(100, 0).UTC()}}
	if err := r.SetMachineSpec(spec); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load("m-1")
	if err != nil {
		t.Fatal(err)
	}
	gotSpec, err := got.MachineSpec()
	if err != nil {
		t.Fatal(err)
	}
	if got.Ref != r.Ref || got.Mode != subject.MigrationTarget || !proto.Equal(gotSpec, spec) || got.Receive.Endpoint != "ch-migrate://h:1/t" || !got.Receive.Expires.Equal(r.Receive.Expires) {
		t.Fatalf("Load = %+v, spec %v", got, gotSpec)
	}
	raw, _ := os.ReadFile(filepath.Join(s.Dir("m-1"), "state.json"))
	if !strings.Contains(string(raw), `"mode": "MigrationTarget"`) {
		t.Fatalf("the mode is not written by name:\n%s", raw)
	}
	for _, p := range []string{s.Dir("m-1"), filepath.Join(s.Dir("m-1"), "state.json")} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]os.FileMode{true: 0o700, false: 0o600}[fi.IsDir()]; fi.Mode().Perm() != want {
			t.Fatalf("%s: mode %v, want %v", p, fi.Mode().Perm(), want)
		}
	}
	ids, err := s.IDs()
	if err != nil || !slices.Equal(ids, []string{"m-1"}) {
		t.Fatalf("IDs = %v, %v", ids, err)
	}
	if err := s.Remove("m-1"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.IDs(); len(ids) != 0 {
		t.Fatalf("IDs after Remove = %v", ids)
	}
}

func TestSaveRefusesABadID(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "../x", "a/b", ".hidden", strings.Repeat("a", 64)} {
		if err := s.Save(&Record{Ref: Ref{ID: id}}); err == nil {
			t.Errorf("Save of id %q succeeded", id)
		}
	}
}

func TestSubjects(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadSubjects()
	if err != nil || len(got) != 0 {
		t.Fatalf("LoadSubjects of nothing = %v, %v", got, err)
	}
	tr := subject.NewTracker(subject.NodeTier)
	if err := tr.Acquire("web", "m-1", 1, subject.Active); err != nil {
		t.Fatal(err)
	}
	tr.Release("web", "m-1")
	st, _ := tr.Snapshot("web")
	if err := s.SaveSubjects(map[string]subject.SubjectState{"web": st}); err != nil {
		t.Fatal(err)
	}
	got, err = s.LoadSubjects()
	if err != nil {
		t.Fatal(err)
	}
	restored := subject.NewTracker(subject.NodeTier)
	if err := restored.Restore("web", got["web"]); err != nil {
		t.Fatal(err)
	}
	// The tombstone survived: the released id is CONFLICT.
	if err := restored.Acquire("web", "m-1", 1, subject.Active); err == nil {
		t.Fatal("a released holder was acquired again after a restore")
	}
}

func TestWriteFileAtomicLeavesNoTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.json")
	for _, content := range []string{"one", "two"} {
		if err := WriteFileAtomic(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("directory holds %v", entries)
	}
	if data, _ := os.ReadFile(path); string(data) != "two" {
		t.Fatalf("content %q", data)
	}
}

func TestBadIDsNameNoDirectory(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSubjects(map[string]subject.SubjectState{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", ".", "..", "../x", "a/b", ".hidden"} {
		if err := s.Remove(id); err == nil {
			t.Errorf("Remove(%q) succeeded", id)
		}
		if _, err := s.Load(id); err == nil || errors.Is(err, ErrNoRecord) {
			t.Errorf("Load(%q) = %v, want an invalid id", id, err)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Dir(%q) did not panic", id)
				}
			}()
			_ = s.Dir(id)
		}()
	}
	if _, err := os.Stat(filepath.Join(root, "node.json")); err != nil {
		t.Fatalf("the state directory after the Removes: %v", err)
	}
}

// TestRemoveIsDurable: Remove fsyncs the directory the machine's was in, or a
// power loss could bring its record back; one that cannot is an error, also
// when a repeated Remove finds nothing left to delete.
func TestRemoveIsDurable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.mkdir("m-1"); err != nil {
		t.Fatal(err)
	}
	// Writable, but not to be opened, so not to be fsynced either.
	vm := filepath.Join(s.Root(), "vm")
	if err := os.Chmod(vm, 0o300); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := s.Remove("m-1"); !errors.Is(err, os.ErrPermission) {
			t.Errorf("Remove %d without the fsync: %v, want its error", i, err)
		}
	}
	if err := os.Chmod(vm, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Dir("m-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the machine's directory: %v, want none", err)
	}
	if err := s.Remove("m-1"); err != nil {
		t.Error(err)
	}
}
