// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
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

// An EmptyDisk that does not fit is INSUFFICIENT_CAPACITY, and leaves
// nothing behind, not even the machine's scratch directory. It is refused before
// anything is allocated, on a filesystem of its own (scratchShared is false here)
// as well: an allocation that ends with ENOSPC has filled the filesystem.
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
	// In a directory that is not there no allocation can begin: it would answer
	// ENOENT. This comes first, so that a runtime that tries does not fill the
	// filesystem of whoever runs the test.
	if err := s.allocateScratch(filepath.Join(s.cfg.ScratchDir, "missing", "disk"), huge); !isInsufficientCapacity(err) {
		t.Fatalf("an EmptyDisk of %d bytes was to be allocated: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY before that", huge, err)
	}
	v := emptyDisk("huge", huge)
	err := s.prepareVolume(id, v)
	if status.Code(err) != codes.ResourceExhausted || eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
		t.Fatalf("an EmptyDisk of %d bytes: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", huge, err)
	}
	if _, err := os.Lstat(s.scratchDir(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the machine's scratch directory: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(s.store.Dir(id), volumeFile(v))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the machine's link: %v", err)
	}
}

// Through the ERI: an EmptyDisk is allocated in the scratch directory,
// and Delete removes a machine's scratch.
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
}

// avail is how many bytes dir's filesystem has free.
func avail(t *testing.T, dir string) int64 {
	t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// isInsufficientCapacity reports whether err is RESOURCE_EXHAUSTED with
// the reason INSUFFICIENT_CAPACITY.
func isInsufficientCapacity(err error) bool {
	return status.Code(err) == codes.ResourceExhausted && eristatus.Reason(err) == eristatus.ReasonInsufficientCapacity
}

// scratchFits counts a machine's EmptyDisks together; other volumes take
// no scratch.
func TestScratchFits(t *testing.T) {
	s := scratchServer(t)
	if err := os.MkdirAll(s.cfg.ScratchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	free := avail(t, s.cfg.ScratchDir)
	block := &machinev1alpha1.Volume{Name: "b", Bus: "virtio", Device: &corev1alpha1.VolumeDevice{Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: "/dev/null"}}}
	if err := s.scratchFits(spec("", block, emptyDisk("small", 1<<20))); err != nil {
		t.Fatalf("a small EmptyDisk: %v", err)
	}
	for what, sp := range map[string]*machinev1alpha1.MachineSpec{
		"one that does not fit":        spec("", emptyDisk("huge", free+1<<40)),
		"two that do not fit together": spec("", emptyDisk("a", free/3*2), emptyDisk("b", free/3*2)),
	} {
		if err := s.scratchFits(sp); !isInsufficientCapacity(err) {
			t.Errorf("%s: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", what, err)
		}
	}
	if entries, _ := os.ReadDir(s.cfg.ScratchDir); len(entries) != 0 {
		t.Fatalf("scratchFits left %v", entries)
	}
}

// A Create whose EmptyDisks do not fit is INSUFFICIENT_CAPACITY, and
// creates and acquires nothing: no record, no directory, no scratch, no
// unit, no holder. So the computelet, finding no machine, rejects the copy.
func TestCreateThatDoesNotFit(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	huge := emptyDisk("huge", avail(t, h.srv.cfg.ScratchDir)+1<<40)
	for _, mode := range []corev1alpha1.GrantMode{active, corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET} {
		r := ref(unique("m"), unique("machine"), 1)
		_, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: mode, Spec: spec("", huge)})
		t.Cleanup(func() {
			_, _ = h.client.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: r})
		})
		if !isInsufficientCapacity(err) {
			t.Fatalf("%v: Create with an EmptyDisk that does not fit: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", mode, err)
		}
		if _, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id}); status.Code(err) != codes.NotFound {
			t.Fatalf("%v: GetMachine after the refused Create: %v, want NotFound", mode, err)
		}
		for _, p := range []string{h.srv.store.Dir(r.Id), h.srv.scratchDir(r.Id)} {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%v: %s after the refused Create: %v", mode, p, err)
			}
		}
		if st, err := h.cfg.Launcher.Status(ctx, r.Id); err != nil || st.State != launcher.Unknown {
			t.Fatalf("%v: the unit after the refused Create: %v, %v", mode, st, err)
		}
		if _, held := h.srv.tracker.Snapshot(r.MachineId); held {
			t.Fatalf("%v: the refused Create acquired machine %s", mode, r.MachineId)
		}
	}
}

// A repeated Create of a machine the host has, whose EmptyDisk does not
// fit (a crash before the machine's first boot, the space taken since),
// is INSUFFICIENT_CAPACITY too, and GetMachine finds the machine. The
// computelet asks GetMachine before it rejects a copy, so it reports
// Ready=False/InsufficientCapacity and retries; it never rejects a copy
// the host keeps.
func TestRepeatedCreateAnswersInsufficientCapacity(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	sp := spec("", emptyDisk("huge", avail(t, h.srv.cfg.ScratchDir)+1<<40))
	t.Cleanup(func() {
		_, _ = h.client.DeleteMachine(context.Background(), &machinev1alpha1.DeleteMachineRequest{Ref: r})
	})
	// What a Create left before a crash: the holder and the record.
	if err := h.srv.withSubject(r.MachineId, func(tr *subject.Tracker) error {
		return tr.Acquire(r.MachineId, r.Id, r.Epoch, subject.Active)
	}); err != nil {
		t.Fatal(err)
	}
	rec := &vmstate.Record{Ref: vmstate.Ref{ID: r.Id, MachineID: r.MachineId, Epoch: r.Epoch}, Mode: subject.Active, Boot: "huge"}
	if err := rec.SetMachineSpec(sp); err != nil {
		t.Fatal(err)
	}
	if err := h.srv.store.Save(rec); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: sp})
	if !isInsufficientCapacity(err) {
		t.Fatalf("a repeated Create whose EmptyDisk does not fit: %v (reason %q), want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", err, eristatus.Reason(err))
	}
	if _, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id}); err != nil {
		t.Fatalf("GetMachine after the repeated Create: %v, want the machine", err)
	}
	if _, held := h.srv.tracker.Snapshot(r.MachineId); !held {
		t.Fatalf("the repeated Create let go of machine %s", r.MachineId)
	}
}

// An AttachVolume of an EmptyDisk that does not fit is
// INSUFFICIENT_CAPACITY, and leaves nothing behind: no disk, no link, no
// volume in the machine.
func TestAttachEmptyDiskThatDoesNotFit(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	huge := emptyDisk("huge", avail(t, h.srv.cfg.ScratchDir)+1<<40)
	_, err := h.client.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: huge})
	if !isInsufficientCapacity(err) {
		t.Fatalf("attaching an EmptyDisk that does not fit: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", err)
	}
	for _, p := range []string{filepath.Join(h.srv.store.Dir(r.Id), volumeFile(huge)), h.srv.scratchDir(r.Id)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s after the refused Attach: %v", p, err)
		}
	}
	resp, err := h.client.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: r.Id})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(resp.GetMachine().GetVolumes()); len(got) != 0 {
		t.Fatalf("volumes after the refused Attach: %v", got)
	}
}

// sameFilesystem compares the device ids of two paths.
func TestSameFilesystem(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	if same, err := sameFilesystem(a, b); err != nil || !same {
		t.Fatalf("two directories of one filesystem: %v, %v", same, err)
	}
	if same, err := sameFilesystem(a, "/proc"); err != nil || same {
		t.Fatalf("a directory and /proc: %v, %v", same, err)
	}
	if _, err := sameFilesystem(a, filepath.Join(a, "missing")); err == nil {
		t.Fatal("a missing path: no error")
	}
}

// The reserve: as configured, none when negative, and by default the
// larger of DefaultScratchReserve and 1 % of the filesystem.
func TestScratchReserve(t *testing.T) {
	fs := func(size int64) *unix.Statfs_t { return &unix.Statfs_t{Bsize: 4096, Blocks: uint64(size / 4096)} }
	for _, c := range []struct {
		what       string
		configured int64
		st         *unix.Statfs_t
		want       int64
	}{
		{"default, a small filesystem", 0, fs(1 << 30), DefaultScratchReserve},
		{"default, a large filesystem", 0, fs(100 << 30), (100 << 30) / 100},
		{"configured", 1 << 20, fs(100 << 30), 1 << 20},
		{"none", -1, fs(100 << 30), 0},
	} {
		if got := scratchReserve(c.configured, c.st); got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
}

// A scratch directory on the state directory's filesystem keeps the
// reserve free: scratchFits counts it, and so does prepareEmptyDisk
// (an Attach, a Create resumed), which then leaves nothing behind. On a
// filesystem of its own the scratch directory keeps none.
func TestScratchKeepsTheReserve(t *testing.T) {
	s := scratchServer(t)
	if err := os.MkdirAll(s.cfg.ScratchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	free := avail(t, s.cfg.ScratchDir)
	s.cfg.ScratchReserve = free / 2
	big := spec("", emptyDisk("big", free/4*3))
	s.scratchShared = false
	if err := s.scratchFits(big); err != nil {
		t.Fatalf("a scratch directory of its own, a disk of 3/4 of the free space: %v", err)
	}
	s.scratchShared = true
	if err := s.scratchFits(big); !isInsufficientCapacity(err) {
		t.Fatalf("a shared scratch directory, a disk of 3/4 of the free space and half reserved: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", err)
	}
	if err := s.scratchFits(spec("", emptyDisk("small", 1<<20))); err != nil {
		t.Fatalf("a shared scratch directory, a small disk: %v", err)
	}
	id := "m1"
	if err := os.MkdirAll(s.store.Dir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	v := big.GetVolumes()[0]
	if err := s.prepareVolume(id, v); !isInsufficientCapacity(err) {
		t.Fatalf("prepareVolume of a disk into the reserve: %v, want RESOURCE_EXHAUSTED/INSUFFICIENT_CAPACITY", err)
	}
	for _, p := range []string{s.scratchDir(id), filepath.Join(s.store.Dir(id), volumeFile(v))} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s after the refused disk: %v", p, err)
		}
	}
}

// The daemon warns at startup when the scratch directory shares the state
// directory's filesystem, and keeps quiet when it has one of its own.
func TestSharedScratchWarns(t *testing.T) {
	h := newHost(t, nil)
	logs := &logBuffer{}
	h.cfg.Log = slog.New(slog.NewTextHandler(logs, nil))
	h.restart(t)
	if !h.srv.scratchShared {
		t.Fatal("the default scratch directory does not share the state directory's filesystem")
	}
	if !strings.Contains(logs.String(), "shares a filesystem with the state directory") {
		t.Fatalf("no warning for a shared scratch directory; the log:\n%s", logs)
	}

	own, err := os.MkdirTemp("/dev/shm", "ectobase-scratch-")
	if err != nil {
		t.Skipf("no /dev/shm for a scratch directory of its own: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(own) })
	if same, err := sameFilesystem(own, h.cfg.StateDir); err != nil || same {
		t.Skipf("/dev/shm is the state directory's filesystem (%v)", err)
	}
	logs = &logBuffer{}
	h.cfg.Log, h.cfg.ScratchDir = slog.New(slog.NewTextHandler(logs, nil)), own
	h.restart(t)
	if h.srv.scratchShared {
		t.Fatalf("a scratch directory in %s shares the state directory's filesystem", own)
	}
	if strings.Contains(logs.String(), "shares a filesystem") {
		t.Fatalf("a warning for a scratch directory of its own; the log:\n%s", logs)
	}
}

// A scratch directory that exists (the chart's hostPath creates it 0755)
// is made 0700 at startup, as the state directory is.
func TestScratchDirIsMadePrivate(t *testing.T) {
	h := newHost(t, nil)
	dir := filepath.Join(chtest.ShortDir(t, "ch-scratch-"), "scratch")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.cfg.ScratchDir = dir
	h.restart(t)
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the scratch directory: %v, %v; want mode 0700", fi.Mode(), err)
	}
}
