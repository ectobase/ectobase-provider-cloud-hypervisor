// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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
		done <- Pump(ctx, path, &Pace{}, in, func(b []byte) { mu.Lock(); defer mu.Unlock(); out.Write(b) })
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
	go func() { done <- Pump(ctx, path, &Pace{}, in, func([]byte) {}) }()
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
	out := func([]byte) {
		mu.Lock()
		if returned {
			violated = true
		}
		inOut = true
		mu.Unlock()
		once.Do(func() { close(first) })
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		inOut = false
		mu.Unlock()
	}
	done := make(chan error, 1)
	go func() { done <- Pump(ctx, path, &Pace{}, make(chan []byte), out) }()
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

// A client that closes its input while the VM is off (no socket) ends the
// session at once.
func TestPumpEndsWhenInputClosesWhileOff(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	in := make(chan []byte)
	done := make(chan error, 1)
	go func() { done <- Pump(t.Context(), path, &Pace{}, in, func([]byte) {}) }()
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
		done <- Pump(ctx, path, &Pace{}, in, func(b []byte) { mu.Lock(); defer mu.Unlock(); out.Write(b) })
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

// The VMM has read what Pump wrote before Pump returns, so none of it
// comes after the input of the next session.
func TestPumpEndsOnceTheVMMHasTheInput(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	var got atomic.Int64
	serve(t, path, func(c net.Conn) {
		time.Sleep(200 * time.Millisecond) // a VMM that is slow to read
		buf := make([]byte, 64)
		for {
			n, err := c.Read(buf)
			got.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	in := make(chan []byte)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Pump(ctx, path, &Pace{}, in, func([]byte) {}) }()
	in <- []byte("one")
	in <- []byte("two")
	time.Sleep(50 * time.Millisecond) // written, not read
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Pump = %v, want Canceled", err)
	}
	if n := got.Load(); n != 6 {
		t.Fatalf("Pump returned when the VMM had %d bytes of 6", n)
	}
}

// Nobody takes the output: Add does not wait, and the newest 1 MiB stays.
func TestOutputDropsTheOldest(t *testing.T) {
	o := NewOutput()
	o.Add([]byte("oldest"))
	o.Add(bytes.Repeat([]byte("x"), maxOutput-3))
	o.Add([]byte("new"))
	b := o.Next(t.Context())
	if len(b) != maxOutput || b[0] != 'x' || !bytes.HasSuffix(b, []byte("xnew")) {
		t.Fatalf("got %d bytes, %q ... %q", len(b), b[:3], b[len(b)-4:])
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if b := o.Next(ctx); b != nil {
		t.Fatalf("Next = %q after its context ended", b)
	}
}

// Output that comes while Next takes what was there leaves a signal behind. The
// Next after it waits for output and does not end.
func TestOutputLosesNothing(t *testing.T) {
	o := NewOutput()
	const n = 100_000
	go func() {
		for range n {
			o.Add([]byte("x"))
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for got := 0; got < n; {
		b := o.Next(ctx)
		if b == nil {
			t.Fatalf("Next ended after %d bytes of %d", got, n)
		}
		got += len(b)
	}
}

// The VM gets its input at the pace, whatever the caller sends at once, and all
// of it. The pace is the VM's: the next session has no new burst.
func TestPumpKeepsThePaceOfTheVM(t *testing.T) {
	path := filepath.Join(socketDir(t), "serial.sock")
	var got atomic.Int64
	serve(t, path, func(c net.Conn) {
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			got.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	pace := &Pace{}
	start := time.Now()
	for i, size := range []int64{inputBurst + inputRate, inputRate / 2} { // 1 s, then half of one
		in := make(chan []byte, 1)
		in <- make([]byte, size)
		close(in)
		before := got.Load()
		if err := Pump(t.Context(), path, pace, in, func([]byte) {}); err != nil {
			t.Fatal(err)
		}
		if n := got.Load() - before; n != size {
			t.Fatalf("session %d: the VM got %d bytes of %d", i, n, size)
		}
		want := time.Duration(i+2) * time.Second / 2
		if took := time.Since(start); took < want-50*time.Millisecond || took > want+2*time.Second {
			t.Fatalf("session %d was over after %v, want about %v from the start", i, took, want)
		}
	}
}
