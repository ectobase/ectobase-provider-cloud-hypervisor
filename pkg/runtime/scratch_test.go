// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// allocated is how many bytes of path's blocks are allocated.
func allocated(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Blocks * 512
}

// scratchServer is a Server with a store and a scratch directory only.
func scratchServer(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	store, err := vmstate.Open(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: Config{StateDir: store.Root(), ScratchDir: filepath.Join(root, "scratch")}, store: store}
}

// An EmptyDisk lives in the scratch directory, allocated in full, and the
// machine's directory links to it. One that a crash left short gets its
// size; one that has it is left as it is.
func TestPrepareEmptyDisk(t *testing.T) {
	s := scratchServer(t)
	id := "m1"
	dir := s.store.Dir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	v := emptyDisk("data", 1<<20)
	if err := s.prepareVolume(id, v); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.cfg.ScratchDir, id, volumeFile(v))
	if target, err := os.Readlink(filepath.Join(dir, volumeFile(v))); err != nil || target != path {
		t.Fatalf("the machine's %s links to %q (%v), want %q", volumeFile(v), target, err, path)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() != 1<<20 {
		t.Fatalf("the disk: %v, %v", fi, err)
	}
	if n := allocated(t, path); n < 1<<20 {
		t.Fatalf("the disk has %d bytes allocated, want all %d", n, 1<<20)
	}
	// Written by the guest: kept.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := s.prepareVolume(id, v); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || len(b) != 1<<20 || string(b[:4]) != "data" {
		t.Fatalf("the disk after a second prepareVolume: %d bytes, %v", len(b), err)
	}
	if !s.volumeFileIs(id, v) {
		t.Fatal("volumeFileIs refuses the disk prepareVolume made")
	}
}

// A machine of an earlier version has its EmptyDisk as a file in its own
// directory: it is kept there, never replaced by an empty one.
func TestPrepareEmptyDiskKeepsAnEarlierVersionsDisk(t *testing.T) {
	s := scratchServer(t)
	id := "m1"
	dir := s.store.Dir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	v := emptyDisk("data", 1<<20)
	legacy := filepath.Join(dir, volumeFile(v))
	if err := os.WriteFile(legacy, append([]byte("data"), make([]byte, 1<<20-4)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareVolume(id, v); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(legacy); err != nil || string(b[:4]) != "data" {
		t.Fatalf("the earlier version's disk: %v", err)
	}
	if fi, err := os.Lstat(legacy); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the earlier version's disk was replaced: %v, %v", fi, err)
	}
	if !s.volumeFileIs(id, v) {
		t.Fatal("volumeFileIs refuses the earlier version's disk")
	}
}

// An EmptyDisk that does not fit is RESOURCE_EXHAUSTED, and leaves
// nothing behind.
func TestPrepareEmptyDiskThatDoesNotFit(t *testing.T) {
	s := scratchServer(t)
	id := "m1"
	if err := os.MkdirAll(s.store.Dir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.cfg.ScratchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(s.cfg.ScratchDir, &st); err != nil {
		t.Fatal(err)
	}
	huge := int64(st.Bavail)*int64(st.Bsize) + 1<<40
	v := emptyDisk("huge", huge)
	err := s.prepareVolume(id, v)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("an EmptyDisk of %d bytes: %v, want RESOURCE_EXHAUSTED", huge, err)
	}
	entries, _ := os.ReadDir(filepath.Join(s.cfg.ScratchDir, id))
	if len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
	if _, err := os.Lstat(filepath.Join(s.store.Dir(id), volumeFile(v))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the machine's link: %v", err)
	}
}

// Through the ERI: a Create whose EmptyDisk does not fit is
// RESOURCE_EXHAUSTED; Delete removes a machine's scratch.
func TestEmptyDisksInTheScratchDir(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", emptyDisk("data", 8<<20)))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	scratch := filepath.Join(h.cfg.StateDir, "scratch", r.Id)
	if n := allocated(t, filepath.Join(scratch, "vol-data.img")); n < 8<<20 {
		t.Fatalf("the disk has %d bytes allocated", n)
	}
	if _, err := h.client.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: r}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the machine's scratch after Delete: %v", err)
	}

	var st unix.Statfs_t
	if err := unix.Statfs(h.cfg.StateDir, &st); err != nil {
		t.Fatal(err)
	}
	big := ref(unique("m"), unique("machine"), 1)
	_, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: big, Mode: active,
		Spec: spec("", emptyDisk("huge", int64(st.Bavail)*int64(st.Bsize)+1<<40))})
	t.Cleanup(func() {
		_, _ = h.client.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: big})
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("Create with an EmptyDisk that does not fit: %v, want RESOURCE_EXHAUSTED", err)
	}
}
