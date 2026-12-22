// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package chtest is the integration tests' environment: cloud-hypervisor,
// its firmware and the test guest (named by the dev shell's environment),
// /dev/kvm, the user's systemd manager, and a user and network namespace
// for tap devices.
package chtest

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	"golang.org/x/sys/unix"
)

// The environment the dev shell sets (flake.nix).
const (
	EnvCloudHypervisor = "ECTOBASE_CH_BINARY"
	EnvFirmware        = "ECTOBASE_CH_FIRMWARE"
	EnvGuest           = "ECTOBASE_CH_TEST_GUEST"
	// EnvRequire, set to 1 by `make test-integration`, fails a test whose
	// environment is missing instead of skipping it.
	EnvRequire = "ECTOBASE_CH_REQUIRE_INTEGRATION"
	// envInUserNS marks the re-executed test binary (InUserNS).
	envInUserNS = "ECTOBASE_CH_TEST_IN_USERNS"
)

// Env is what an integration test runs.
type Env struct {
	CloudHypervisor string
	Firmware        string
	// GuestDisk is the test guest's raw disk (nix/test-guest.nix).
	GuestDisk string
}

// missing skips the test, or fails it under EnvRequire.
func missing(t testing.TB, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	if os.Getenv(EnvRequire) == "1" {
		t.Fatalf("integration environment missing: %s", msg)
	}
	t.Skipf("integration environment missing (run in `nix develop` on a host with /dev/kvm and a user systemd manager): %s", msg)
}

// Require returns the environment of a test that runs cloud-hypervisor on
// /dev/kvm, or skips the test. In a package whose TestMain is InUserNS, it
// also skips when no user and network namespace could be entered.
func Require(t testing.TB) Env {
	t.Helper()
	if noNamespace != "" {
		missing(t, "no user and network namespace: %s", noNamespace)
	}
	e := Env{
		CloudHypervisor: os.Getenv(EnvCloudHypervisor),
		Firmware:        os.Getenv(EnvFirmware),
	}
	if g := os.Getenv(EnvGuest); g != "" {
		e.GuestDisk = filepath.Join(g, "disk.raw")
	}
	for name, v := range map[string]string{EnvCloudHypervisor: e.CloudHypervisor, EnvFirmware: e.Firmware, EnvGuest: e.GuestDisk} {
		if v == "" {
			missing(t, "%s is not set", name)
		}
		if _, err := os.Stat(v); err != nil {
			missing(t, "%s: %v", name, err)
		}
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		missing(t, "/dev/kvm: %v", err)
	}
	_ = f.Close()
	return e
}

// RequireSystemd skips the test unless the user's systemd manager answers
// on its bus.
func RequireSystemd(t testing.TB) {
	t.Helper()
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		missing(t, "XDG_RUNTIME_DIR is not set")
	}
	if _, err := os.Stat(filepath.Join(dir, "systemd", "private")); err != nil {
		missing(t, "no user systemd manager: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bus")); err != nil {
		missing(t, "no user bus: %v", err)
	}
}

// UserSlice is a slice of the user's manager for the test's units, stopped
// (with whatever still runs in it) when the test ends. systemd keeps a
// slice active after its last unit, and every parent slice its name
// implies ("a-b.slice" is in "a.slice"): the name has no "-", so the slice
// is top-level and none is left over. Stopping a shared parent such as
// ectobase.slice instead would stop the units of tests running at the same
// time. The name carries the test process's pid: the first UserSlice of a
// run stops the slices of runs whose process is gone (ReapStaleSlices),
// which a timeout killed before their cleanups ran.
func UserSlice(t testing.TB) string {
	t.Helper()
	RequireSystemd(t)
	reapOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := ReapStaleSlices(ctx); err != nil {
			t.Logf("reaping the slices of earlier runs: %v", err)
		}
	})
	slice := sliceName(os.Getpid())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := sd.NewUserConnectionContext(ctx)
		if err != nil {
			t.Logf("cleanup: connecting to systemd: %v", err)
			return
		}
		defer conn.Close()
		done := make(chan string, 1)
		if _, err := conn.StopUnitContext(ctx, slice, "replace", done); err != nil {
			t.Logf("cleanup: stopping %s: %v", slice, err)
			return
		}
		select {
		case r := <-done:
			if r != "done" {
				t.Logf("cleanup: stopping %s: %s", slice, r)
			}
		case <-ctx.Done():
			t.Logf("cleanup: stopping %s: %v", slice, ctx.Err())
		}
	})
	return slice
}

// ShortDir is a fresh directory under /tmp, short enough for unix socket
// paths (107 bytes), removed when the test ends.
func ShortDir(t testing.TB, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// CopyGuest copies the guest disk to path, writable.
func CopyGuest(t testing.TB, e Env, path string) {
	t.Helper()
	data, err := os.ReadFile(e.GuestDisk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// InUserNS runs the tests of a package in a new user and network namespace
// in which the test process is root, so it can create tap devices: it
// re-executes the test binary under unshare(1) and returns its exit code.
// cloud-hypervisor, started by the user's systemd manager, stays outside;
// tap descriptors reach it over its API socket. As root (CI as root, or
// already re-executed) it runs the tests directly. Where `unshare -rn true`
// is missing or fails, it fails under EnvRequire; otherwise it runs the
// tests, and Require skips each integration test, saying why.
func InUserNS(m *testing.M) int {
	if os.Getenv(envInUserNS) == "1" {
		// A new network namespace has its loopback down.
		if err := LinkUp("lo"); err != nil {
			fmt.Fprintln(os.Stderr, "chtest: bringing up lo:", err)
			return 1
		}
		return m.Run()
	}
	if os.Geteuid() == 0 {
		return m.Run()
	}
	unshare, err := usableUnshare()
	if err != nil {
		if os.Getenv(EnvRequire) == "1" {
			fmt.Fprintf(os.Stderr, "chtest: integration environment missing: no user and network namespace: %v\n", err)
			return 1
		}
		// Every test that needs the namespace skips, saying why (Require).
		noNamespace = err.Error()
		fmt.Fprintf(os.Stderr, "chtest: no user and network namespace (%v); the integration tests skip\n", err)
		return m.Run()
	}
	cmd := exec.Command(unshare, append([]string{"--user", "--map-root-user", "--net", "--", os.Args[0]}, os.Args[1:]...)...)
	cmd.Env = append(os.Environ(), envInUserNS+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "chtest:", err)
		return 1
	}
	return 0
}

// noNamespace is why InUserNS could not enter a user and network namespace,
// "" when it did or was not used. Require skips (or fails) a test then.
var noNamespace string

// usableUnshare returns unshare(1)'s path once `unshare -rn true` succeeds:
// unprivileged user namespaces may be missing or disabled.
func usableUnshare() (string, error) {
	path, err := exec.LookPath("unshare")
	if err != nil {
		return "", fmt.Errorf("unshare(1) not found: %w", err)
	}
	if out, err := exec.Command(path, "-rn", "true").CombinedOutput(); err != nil {
		return "", fmt.Errorf("unshare -rn true: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return path, nil
}

// Serial is a connection to a VM's serial socket. cloud-hypervisor replays
// the output it buffered while no client was connected, and a new
// connection replaces the old one.
type Serial struct {
	conn net.Conn
	mu   sync.Mutex
	out  strings.Builder
	done chan struct{}
}

// DialSerial connects to the serial socket at path, waiting up to 30 s for
// it to appear.
func DialSerial(t testing.TB, path string) *Serial {
	t.Helper()
	var conn net.Conn
	deadline := time.Now().Add(30 * time.Second)
	for {
		var err error
		if conn, err = net.Dial("unix", path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serial socket %s: %v", path, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	s := &Serial{conn: conn, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		r := bufio.NewReader(conn)
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			s.mu.Lock()
			s.out.Write(buf[:n])
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close(); <-s.done })
	return s
}

// Output is everything read so far.
func (s *Serial) Output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

// Send writes line and a newline to the guest's console.
func (s *Serial) Send(t testing.TB, line string) {
	t.Helper()
	if _, err := io.WriteString(s.conn, line+"\n"); err != nil {
		t.Fatal(err)
	}
}

// WaitFor waits until the output contains want, and returns the output.
func (s *Serial) WaitFor(t testing.TB, want string, timeout time.Duration) string {
	t.Helper()
	return WaitOutput(t, s.Output, want, timeout)
}

// WaitOutput polls output until it contains want.
func WaitOutput(t testing.TB, output func() string, want string, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		out := output()
		if strings.Contains(out, want) {
			return out
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waited %v for %q on the serial console; got:\n%s", timeout, want, out)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// LinkUp sets the network device name up, as `ip link set <name> up` does.
func LinkUp(name string) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// InOurNetwork prefixes argv, a command a unit of the user's systemd
// manager runs, so that it runs in this test process's user and network
// namespaces (InUserNS), where the tests' sockets listen on 127.0.0.1.
// Outside them it returns argv as it is.
func InOurNetwork(argv []string) ([]string, error) {
	if os.Getenv(envInUserNS) != "1" {
		return argv, nil
	}
	nsenter, err := exec.LookPath("nsenter")
	if err != nil {
		return nil, err
	}
	return append([]string{nsenter, "-t", strconv.Itoa(os.Getpid()), "-U", "-n", "--preserve-credentials"}, argv...), nil
}

// slicePrefix starts the name of every test slice (UserSlice).
const slicePrefix = "ectobasetest"

var reapOnce sync.Once

// sliceName is a new test slice's name for the test process pid:
// ectobasetest<pid>x<random hex>.slice.
func sliceName(pid int) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s%dx%s.slice", slicePrefix, pid, hex.EncodeToString(b))
}

// slicePid is the test process pid a slice's name carries, or 0 (a name of
// an earlier format).
func slicePid(slice string) int {
	rest, ok := strings.CutPrefix(strings.TrimSuffix(slice, ".slice"), slicePrefix)
	if !ok {
		return 0
	}
	digits, _, ok := strings.Cut(rest, "x")
	if !ok {
		return 0
	}
	pid, err := strconv.Atoi(digits)
	if err != nil {
		return 0
	}
	return pid
}

// ReapStaleSlices stops the test slices of the user's manager whose test
// process is gone, with their units: what runs killed by their timeout
// left. A slice of a run still going (its process lives) is left, and so
// is one of an earlier name format, whose process is unknown.
func ReapStaleSlices(ctx context.Context) error {
	conn, err := sd.NewUserConnectionContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	units, err := conn.ListUnitsByPatternsContext(ctx, nil, []string{slicePrefix + "*.slice"})
	if err != nil {
		return err
	}
	var errs []error
	for _, u := range units {
		pid := slicePid(u.Name)
		if pid == 0 || unix.Kill(pid, 0) == nil || !errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			continue
		}
		done := make(chan string, 1)
		if _, err := conn.StopUnitContext(ctx, u.Name, "replace", done); err != nil {
			errs = append(errs, fmt.Errorf("stopping %s: %w", u.Name, err))
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.Join(errs...)
}
