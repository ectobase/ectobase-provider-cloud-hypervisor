// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// With the sandbox on, a host without the rbd module loaded gets a
// warning: DeviceAllow=block-* covers only the block drivers loaded when
// a VM's unit starts. Without the sandbox, or with rbd loaded, none.
func TestWarnUnloadedRbd(t *testing.T) {
	loaded, missing := t.TempDir(), filepath.Join(t.TempDir(), "rbd")
	for _, c := range []struct {
		what      string
		noSandbox bool
		module    string
		warn      bool
	}{
		{"sandboxed, rbd not loaded", false, missing, true},
		{"sandboxed, rbd loaded", false, loaded, false},
		{"unsandboxed, rbd not loaded", true, missing, false},
	} {
		logs := &logBuffer{}
		warnUnloadedRbd(slog.New(slog.NewTextHandler(logs, nil)), Config{NoSandbox: c.noSandbox}, c.module)
		if got := strings.Contains(logs.String(), "rbd"); got != c.warn {
			t.Errorf("%s: warned %v, want %v; the log:\n%s", c.what, got, c.warn, logs)
		}
	}
}
