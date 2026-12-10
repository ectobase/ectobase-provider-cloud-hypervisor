// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chtest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
