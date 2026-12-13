// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ctlsock_test

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/ctlsock"
)

// TestListenIsPrivate: the socket is 0600 whatever the umask, and serves.
func TestListenIsPrivate(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")
	// A stale socket of a crashed process is replaced.
	if err := os.WriteFile(sock, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	lis, err := ctlsock.Listen("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	fi, err := os.Stat(sock)
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the socket: %v, %v; want a socket of mode 0600", fi.Mode(), err)
	}
	go func() {
		if c, err := lis.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dialing the socket: %v", err)
	}
	_ = c.Close()
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("the socket's directory holds %d entries, want the socket only", len(entries))
	}
	if _, err := ctlsock.Listen("tcp://127.0.0.1:0"); err == nil {
		t.Fatal("a TCP endpoint was taken")
	}
}

// A socket another process still serves is never replaced: a second
// daemon on the same endpoint is refused. Once it no longer answers, it
// is stale and replaced.
func TestListenRefusesASocketThatAnswers(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "ctl.sock")
	first, err := ctlsock.Listen("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	if lis, err := ctlsock.Listen("unix://" + sock); err == nil {
		_ = lis.Close()
		t.Fatal("a second Listen replaced a socket that answers")
	}
	if c, err := net.Dial("unix", sock); err != nil {
		t.Fatalf("the first listener's socket after the refusal: %v", err)
	} else {
		_ = c.Close()
	}
	// The listener does not unlink its socket on Close: it is stale now.
	_ = first.Close()
	second, err := ctlsock.Listen("unix://" + sock)
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	_ = second.Close()
}
