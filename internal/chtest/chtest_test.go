// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chtest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	sd "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
)

// fakeUnshare puts an unshare(1) that exits with code on a PATH of its own.
func fakeUnshare(t *testing.T, code int) {
	t.Helper()
	dir := t.TempDir()
	if code >= 0 {
		script := fmt.Sprintf("#!/bin/sh\nexit %d\n", code)
		if err := os.WriteFile(filepath.Join(dir, "unshare"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestUsableUnshare(t *testing.T) {
	for _, tt := range []struct {
		name string
		code int // -1: no unshare(1)
		want string
	}{
		{name: "works", code: 0},
		{name: "fails", code: 1, want: "unshare -rn true"},
		{name: "missing", code: -1, want: "unshare(1) not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeUnshare(t, tt.code)
			path, err := usableUnshare()
			if tt.want == "" {
				if err != nil || path == "" {
					t.Fatalf("%q, %v", path, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("%q, %v; want an error naming %q", path, err, tt.want)
			}
		})
	}
}

// recorder is a testing.TB that records Skipf and Fatalf and stops there.
type recorder struct {
	testing.TB
	skipped, failed string
}

type stop struct{}

func (r *recorder) Helper() {}
func (r *recorder) Skipf(format string, args ...any) {
	r.skipped = fmt.Sprintf(format, args...)
	panic(stop{})
}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failed = fmt.Sprintf(format, args...)
	panic(stop{})
}

func run(f func(testing.TB)) (r *recorder) {
	r = &recorder{}
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(stop); !ok {
				panic(v)
			}
		}
	}()
	f(r)
	return r
}

// A test of a package whose TestMain could not enter a namespace skips, or
// fails under EnvRequire; it never runs without one.
func TestRequireWithoutNamespace(t *testing.T) {
	old := noNamespace
	noNamespace = "unshare -rn true: exit status 1"
	t.Cleanup(func() { noNamespace = old })

	t.Setenv(EnvRequire, "")
	r := run(func(tb testing.TB) { Require(tb) })
	if !strings.Contains(r.skipped, "no user and network namespace: unshare -rn true") || r.failed != "" {
		t.Errorf("skipped %q, failed %q", r.skipped, r.failed)
	}
	t.Setenv(EnvRequire, "1")
	r = run(func(tb testing.TB) { Require(tb) })
	if !strings.Contains(r.failed, "no user and network namespace") || r.skipped != "" {
		t.Errorf("under %s: skipped %q, failed %q", EnvRequire, r.skipped, r.failed)
	}
}

// A test's slice is a top-level one of its own (no ectobase.slice above
// it, which tests running at the same time share), and it is stopped with
// the test, together with whatever still runs in it.
func TestUserSlice(t *testing.T) {
	RequireSystemd(t)
	ctx := context.Background()
	conn, err := sd.NewUserConnectionContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var slice string
	t.Run("in it", func(t *testing.T) {
		slice = UserSlice(t)
		if strings.Contains(strings.TrimSuffix(slice, ".slice"), "-") || !strings.HasPrefix(slice, "ectobase") {
			t.Fatalf("UserSlice = %q, want a top-level ectobase… slice", slice)
		}
		done := make(chan string, 1)
		props := []sd.Property{
			sd.PropExecStart([]string{"/bin/sh", "-c", "exec sleep 600"}, false),
			sd.PropSlice(slice),
		}
		if _, err := conn.StartTransientUnitContext(ctx, strings.TrimSuffix(slice, ".slice")+"-sleep.service", "fail", props, done); err != nil {
			t.Fatal(err)
		}
		if r := <-done; r != "done" {
			t.Fatalf("starting a unit in %s: %s", slice, r)
		}
		p, err := conn.GetUnitTypePropertyContext(ctx, slice, "Slice", "Slice")
		if err != nil || p.Value != godbus.MakeVariant("-.slice") {
			t.Fatalf("%s is in %v, %v; want -.slice", slice, p, err)
		}
	})
	p, err := conn.GetUnitPropertyContext(ctx, slice, "ActiveState")
	if err != nil || p.Value != godbus.MakeVariant("inactive") {
		t.Fatalf("%s after the test: %v, %v; want inactive", slice, p, err)
	}
}

// A slice that a test run killed by its timeout left behind (its process
// is gone) is stopped by the next run; a live run's is left.
func TestReapStaleSlices(t *testing.T) {
	RequireSystemd(t)
	ctx := context.Background()
	conn, err := sd.NewUserConnectionContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	stale := sliceName(gone.Process.Pid)
	live := UserSlice(t)
	for _, slice := range []string{stale, live} {
		done := make(chan string, 1)
		props := []sd.Property{sd.PropExecStart([]string{"/bin/sh", "-c", "exec sleep 600"}, false), sd.PropSlice(slice)}
		if _, err := conn.StartTransientUnitContext(ctx, strings.TrimSuffix(slice, ".slice")+"-sleep.service", "fail", props, done); err != nil {
			t.Fatal(err)
		}
		if r := <-done; r != "done" {
			t.Fatalf("starting a unit in %s: %s", slice, r)
		}
	}
	t.Cleanup(func() {
		done := make(chan string, 1)
		_, _ = conn.StopUnitContext(ctx, stale, "replace", done)
	})
	if err := ReapStaleSlices(ctx); err != nil {
		t.Fatal(err)
	}
	for slice, want := range map[string]string{stale: "inactive", live: "active"} {
		p, err := conn.GetUnitPropertyContext(ctx, slice, "ActiveState")
		if err != nil || p.Value != godbus.MakeVariant(want) {
			t.Errorf("%s after the reap: %v, %v; want %s", slice, p, err, want)
		}
	}
}
