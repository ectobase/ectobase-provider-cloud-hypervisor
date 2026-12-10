// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"errors"
	"io"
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

func TestReleaseIsIdempotent(t *testing.T) {
	var s Sessions
	release, _ := s.Acquire("m")
	release()
	if _, ok := s.Acquire("m"); !ok {
		t.Fatal("session after release refused")
	}
	release() // a second call must not end the new session
	if _, ok := s.Acquire("m"); ok {
		t.Fatal("a repeated release freed another session")
	}
}

// socketDir is a short directory for unix sockets.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "console-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// serve listens at path and hands every connection to handle.
func serve(t *testing.T, path string, handle func(net.Conn)) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var conns sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); conns.Wait() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() { defer conns.Done(); defer func() { _ = c.Close() }(); handle(c) }()
		}
	}()
}

func TestPumpCancelUnblocksAWrite(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	stop := make(chan struct{})
	defer close(stop)
	// A guest that never reads: writes fill the socket buffer and block.
	serve(t, path, func(net.Conn) { <-stop })
	in := make(chan []byte, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Pump(ctx, path, in, func([]byte) error { return nil }) }()
	big := make([]byte, 8<<20)
	in <- big
	in <- big
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Pump = %v, want Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pump stayed blocked in a write after ctx ended")
	}
}

func TestPumpNoOutAfterReturn(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	// A chatty guest.
	serve(t, path, func(c net.Conn) {
		for {
			if _, err := c.Write([]byte("tick\n")); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	var inOut, returned, violated bool
	first := make(chan struct{})
	var once sync.Once
	out := func([]byte) error {
		mu.Lock()
		if returned {
			violated = true
		}
		inOut = true
		mu.Unlock()
		once.Do(func() { close(first) })
		<-ctx.Done() // a Send that ends with the stream
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		inOut = false
		mu.Unlock()
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- Pump(ctx, path, make(chan []byte), out) }()
	<-first
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Pump = %v, want Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pump did not return")
	}
	mu.Lock()
	if inOut {
		t.Error("out still running after Pump returned")
	}
	returned = true
	mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if violated {
		t.Error("out called after Pump returned")
	}
}

func TestPumpOutErrorEnds(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	serve(t, path, func(c net.Conn) {
		_, _ = c.Write([]byte("hello\n"))
		_, _ = io.Copy(io.Discard, c)
	})
	boom := errors.New("send failed")
	done := make(chan error, 1)
	go func() {
		done <- Pump(t.Context(), path, make(chan []byte), func([]byte) error { return boom })
	}()
	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Fatalf("Pump = %v, want %v", err, boom)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pump did not end when out failed")
	}
}

// A client that closes its input while the VM is off (no socket) ends the
// session at once.
func TestPumpEndsWhenInputClosesWhileOff(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	in := make(chan []byte)
	done := make(chan error, 1)
	go func() { done <- Pump(t.Context(), path, in, func([]byte) error { return nil }) }()
	time.Sleep(3 * retry)
	close(in)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Pump: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pump did not end when its input closed while the VM was off")
	}
}

// Input sent while the VM is off reaches the guest once it is up.
func TestPumpKeepsInputWhileOff(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	var mu sync.Mutex
	var out bytes.Buffer
	in := make(chan []byte)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Pump(ctx, path, in, func(b []byte) error { mu.Lock(); defer mu.Unlock(); out.Write(b); return nil })
	}()
	sent := make(chan struct{})
	go func() { in <- []byte("early\n"); close(sent) }()
	time.Sleep(3 * retry)
	guest(t, path)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := out.String()
		mu.Unlock()
		if strings.Contains(got, "EARLY") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the guest never got the early input: %q", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	<-sent
	close(in)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
