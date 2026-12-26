// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package launcher_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// userSystemd connects to the user's manager with a prefix of its own.
func userSystemd(t *testing.T) *launcher.Systemd {
	t.Helper()
	chtest.RequireSystemd(t)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	s, err := launcher.NewSystemd(t.Context(), launcher.SystemdOptions{User: true, Prefix: "ectobase-test-" + hex.EncodeToString(b) + "-", Slice: chtest.UserSlice(t), StopTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func waitState(t *testing.T, s *launcher.Systemd, id string, want launcher.State) launcher.Status {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := s.Status(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("unit %s is %+v, want %v", id, st, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestUserManager(t *testing.T) {
	s := userSystemd(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dir := t.TempDir()
	spec := func(script string) launcher.Spec {
		return launcher.Spec{Argv: []string{sh, "-c", script}, Dir: dir, Stamp: dir, Limits: launcher.Limits{MemoryMax: 64 << 20, CPUQuota: time.Second, CPUWeight: 100}}
	}
	t.Cleanup(func() {
		for _, id := range []string{"run", "exit3", "exit0"} {
			_ = s.Kill(context.Background(), id)
		}
	})

	if err := s.Start(ctx, "run", spec("echo $PWD > pwd; exec sleep 600")); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "run", launcher.Running)
	if err := s.Start(ctx, "run", spec("exit 0")); err != launcher.ErrExists {
		t.Fatalf("second Start: %v, want ErrExists", err)
	}
	if err := s.Start(ctx, "exit3", spec("exit 3")); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, "exit0", spec("exit 0")); err != nil {
		t.Fatal(err)
	}
	if st := waitState(t, s, "exit3", launcher.Exited); st.ExitCode != 3 || st.Stamp != dir {
		t.Fatalf("exit3: %+v", st)
	}
	if st := waitState(t, s, "exit0", launcher.Exited); st.ExitCode != 0 || st.Signal != 0 {
		t.Fatalf("exit0: %+v", st)
	}
	if data, err := os.ReadFile(dir + "/pwd"); err != nil || string(data) != dir+"\n" {
		t.Fatalf("the working directory: %q, %v", data, err)
	}
	units, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range units {
		if u.Stamp != dir {
			t.Fatalf("List: %+v, want the stamp %s", u, dir)
		}
	}
	ids := launcher.IDs(units)
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"exit0", "exit3", "run"}) {
		t.Fatalf("List = %v", ids)
	}

	// Another process freezes and thaws it by its reference.
	ctl, err := launcher.NewControl(ctx, s.Ref("run"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ctl.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Status(ctx, "run"); !st.Frozen {
		t.Fatalf("after Control.Freeze: %+v", st)
	}
	if err := ctl.Thaw(ctx); err != nil {
		t.Fatal(err)
	}
	ctl.Close()
	// Frozen, the process stops; SIGKILL still ends it.
	if err := s.Freeze(ctx, "run"); err != nil {
		t.Fatal(err)
	}
	if st, err := s.Status(ctx, "run"); err != nil || !st.Frozen || st.State != launcher.Running {
		t.Fatalf("after Freeze: %+v, %v", st, err)
	}
	if err := s.Thaw(ctx, "run"); err != nil {
		t.Fatal(err)
	}
	if st, err := s.Status(ctx, "run"); err != nil || st.Frozen {
		t.Fatalf("after Thaw: %+v, %v", st, err)
	}
	if err := s.Freeze(ctx, "run"); err != nil {
		t.Fatal(err)
	}
	if err := s.Kill(ctx, "run"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "run", launcher.Unknown)
	for _, id := range []string{"exit3", "exit0", "never"} {
		if err := s.Stop(ctx, id); err != nil {
			t.Fatalf("Stop(%s): %v", id, err)
		}
		waitState(t, s, id, launcher.Unknown)
	}
}

// A sandboxed unit on a real manager: it writes its writable path, not the
// rest of the file system, and reaches its devices.
func TestSandboxOnTheUserManager(t *testing.T) {
	s := userSystemd(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	rw, ro := chtest.ShortDir(t, "rw-"), chtest.ShortDir(t, "ro-")
	t.Cleanup(func() { _ = s.Kill(context.Background(), "sandboxed") })
	script := "touch " + rw + "/ok || exit 1; touch " + ro + "/no 2>/dev/null && exit 2; test -r /dev/kvm -a -w /dev/kvm || exit 3; exit 0"
	if err := s.Start(t.Context(), "sandboxed", launcher.Spec{Argv: []string{sh, "-c", script}, Dir: rw,
		Sandbox: &launcher.Sandbox{WritablePaths: []string{rw}, Devices: []string{"/dev/kvm"}}}); err != nil {
		t.Fatal(err)
	}
	if st := waitState(t, s, "sandboxed", launcher.Exited); st.ExitCode != 0 || st.Signal != 0 {
		t.Fatalf("the sandboxed unit: %+v (1: its writable path is not; 2: the rest is writable; 3: no /dev/kvm)", st)
	}
}

// A process that ends as it is thawed, as a source VMM does after a migration, or that is
// killed while it is frozen, leaves nothing of its unit. systemd often misses the end of
// the thaw then: it does not answer it, and refuses to stop the unit for good.
func TestAProcessThatEndsAsItIsThawed(t *testing.T) {
	s := userSystemd(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	ctl := func(id string) *launcher.Control {
		c, err := launcher.NewControl(t.Context(), s.Ref(id))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	for i := range 20 {
		for _, killed := range []bool{false, true} {
			fifo := filepath.Join(t.TempDir(), "go")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(fifo, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			id := fmt.Sprintf("thawed-%d-%v", i, killed)
			t.Cleanup(func() { _ = s.Kill(context.Background(), id) })
			if err := s.Start(t.Context(), id, launcher.Spec{Argv: []string{sh, "-c", "read x < " + fifo}}); err != nil {
				t.Fatal(err)
			}
			relay := ctl(id)
			time.Sleep(20 * time.Millisecond) // until sh reads
			if err := relay.Freeze(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !killed {
				if _, err := f.WriteString("x\n"); err != nil {
					t.Fatal(err)
				}
				if err := relay.Thaw(t.Context()); err != nil {
					t.Fatalf("%s: Thaw: %v", id, err)
				}
				if st := waitState(t, s, id, launcher.Exited); st.ExitCode != 0 || st.Signal != 0 {
					t.Fatalf("%s: %+v", id, st)
				}
			}
			if err := s.Kill(t.Context(), id); err != nil {
				t.Fatalf("%s: Kill: %v", id, err)
			}
			waitState(t, s, id, launcher.Unknown)
			_ = f.Close()
		}
	}
}
