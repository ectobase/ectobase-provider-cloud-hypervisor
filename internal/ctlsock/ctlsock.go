// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package ctlsock listens on the binary's ERI socket. Whoever can connect
// to it controls the host's VMs, so it is its owner's alone.
package ctlsock

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// CheckFree refuses endpoint when its socket still answers: another
// process serves it.
func CheckFree(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "unix" || u.Host != "" || !filepath.IsAbs(u.Path) {
		return fmt.Errorf("endpoint %q: want unix:///abs/path", endpoint)
	}
	return checkFree(u.Path)
}

func checkFree(path string) error {
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = c.Close()
		return fmt.Errorf("%s is served by another process: refusing to replace it", path)
	}
	return nil
}

// Listen listens on the unix socket of endpoint (unix:///abs/path) with
// mode 0600, whatever the process's umask: it binds the socket in a fresh
// 0700 directory next to the path, sets its mode, and renames it into
// place, so it is never reachable with a wider mode. A stale socket at the
// path is replaced; one that still answers (another daemon's) is not.
func Listen(endpoint string) (net.Listener, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "unix" || u.Host != "" || !filepath.IsAbs(u.Path) {
		return nil, fmt.Errorf("endpoint %q: want unix:///abs/path", endpoint)
	}
	path := u.Path
	if err := checkFree(path); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(path), ".ctlsock-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	bound := filepath.Join(tmp, "s")
	lis, err := net.Listen("unix", bound)
	if err != nil {
		return nil, err
	}
	ul := lis.(*net.UnixListener)
	// The socket moves: closing the listener must not unlink another one.
	ul.SetUnlinkOnClose(false)
	if err := os.Chmod(bound, 0o600); err != nil {
		_ = lis.Close()
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = lis.Close()
		return nil, fmt.Errorf("removing stale socket %s: %w", path, err)
	}
	if err := os.Rename(bound, path); err != nil {
		_ = lis.Close()
		return nil, err
	}
	return lis, nil
}
