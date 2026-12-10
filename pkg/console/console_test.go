// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSessions(t *testing.T) {
	var s Sessions
	release, ok := s.Acquire("m")
	if !ok {
		t.Fatal("first session refused")
	}
	if _, ok := s.Acquire("m"); ok {
		t.Fatal("second session admitted")
	}
	if _, ok := s.Acquire("n"); !ok {
		t.Fatal("another machine's session refused")
	}
	release()
	if _, ok := s.Acquire("m"); !ok {
		t.Fatal("session after release refused")
	}
}

// guest serves a serial socket at path: it greets each connection with
// "boot <n>", upper-cases what it reads, and hangs up after "off".
func guest(t *testing.T, path string) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for n := 1; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("boot " + string(rune('0'+n)) + "\n"))
			buf := make([]byte, 64)
			for {
				k, err := c.Read(buf)
				if err != nil {
					break
				}
				line := strings.TrimSpace(string(buf[:k]))
				_, _ = c.Write([]byte(strings.ToUpper(line) + "\n"))
				if line == "off" {
					break
				}
			}
			_ = c.Close()
		}
	}()
}

func TestPumpReconnects(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "console-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "serial.sock")

	var mu sync.Mutex
	var out bytes.Buffer
	output := func() string { mu.Lock(); defer mu.Unlock(); return out.String() }
	in := make(chan []byte)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Pump(ctx, path, in, func(b []byte) error { mu.Lock(); defer mu.Unlock(); out.Write(b); return nil })
	}()
	// The socket appears late, as a VM that is booting.
	time.Sleep(300 * time.Millisecond)
	guest(t, path)
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(output(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("waited for %q; got %q", want, output())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("boot 1")
	in <- []byte("hello\n")
	waitFor("HELLO")
	in <- []byte("off\n")
	waitFor("boot 2")
	in <- []byte("again\n")
	waitFor("AGAIN")
	close(in)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Pump: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pump did not end when its input closed")
	}
}
