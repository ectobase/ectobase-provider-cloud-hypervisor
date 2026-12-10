// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package console carries a machine's serial console. cloud-hypervisor
// serves the serial port on a unix socket: it buffers output (1 MiB) while
// no client is connected and replays it to the next one, a new connection
// replaces the current one, and the socket closes when the VM shuts down
// and comes back when it boots. So the provider allows one session per
// machine and reconnects across power cycles.
package console

import (
	"context"
	"net"
	"sync"
	"time"
)

// retry is how often Pump redials a socket that is gone.
const retry = 200 * time.Millisecond

// Sessions admits one console session per machine.
type Sessions struct {
	mu   sync.Mutex
	busy map[string]bool
}

// Acquire takes machine id's session; false when one is open. Call release
// when the session ends; calling it again does nothing.
func (s *Sessions) Acquire(id string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] {
		return nil, false
	}
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	s.busy[id] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.busy, id)
		})
	}, true
}

// maxPending is how much input Pump keeps while the VM is off; the rest
// is dropped.
const maxPending = 64 << 10

// Pump carries the console of the serial socket at path: in is written to
// the guest, the guest's output goes to out. It redials while the socket
// is gone (the VM is off), keeping up to 64 KiB of input meanwhile for the
// guest that comes up. It returns when ctx ends, in is closed, or out
// fails; out is never called after Pump returned.
func Pump(ctx context.Context, path string, in <-chan []byte, out func([]byte) error) error {
	var pending []byte
	for {
		conn, done, err := dial(ctx, path, in, &pending)
		if done || err != nil {
			return err
		}
		if len(pending) > 0 {
			// A write to a socket that went away fails; the reader sees it.
			_, _ = conn.Write(pending)
			pending = nil
		}
		done, err = pumpOnce(ctx, conn, in, out)
		if done || err != nil {
			return err
		}
	}
}

// dial connects to the socket at path, retrying while it is gone. Input
// that comes meanwhile is kept in pending; done reports that in closed.
func dial(ctx context.Context, path string, in <-chan []byte, pending *[]byte) (conn net.Conn, done bool, err error) {
	var d net.Dialer
	for {
		conn, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			return conn, false, nil
		}
		wait := time.NewTimer(retry)
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				wait.Stop()
				return nil, true, ctx.Err()
			case data, ok := <-in:
				if !ok {
					wait.Stop()
					return nil, true, nil
				}
				if n := min(len(data), maxPending-len(*pending)); n > 0 {
					*pending = append(*pending, data[:n]...)
				}
			case <-wait.C:
				waiting = false
			}
		}
	}
}

// pumpOnce carries one connection and closes it. done reports that the
// session ended (ctx, in closed or out failed) rather than the socket. It
// returns only after its reader stopped, so out is never called afterwards.
// ctx's end closes conn, which also fails a write blocked on a guest that
// does not read.
func pumpOnce(ctx context.Context, conn net.Conn, in <-chan []byte, out func([]byte) error) (done bool, err error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	outErr := make(chan error, 1) // buffered: the reader never blocks on it
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		buf := make([]byte, 4096)
		for {
			n, rerr := conn.Read(buf)
			if n > 0 {
				if err := out(buf[:n]); err != nil {
					outErr <- err
					return
				}
			}
			if rerr != nil {
				outErr <- nil // the socket ended: redial
				return
			}
		}
	}()
	// finish closes conn and waits for the reader to stop.
	finish := func() { _ = conn.Close(); <-stopped }
	for {
		select {
		case <-ctx.Done():
			finish()
			return true, ctx.Err()
		case err := <-outErr:
			_ = conn.Close()
			if err != nil {
				return true, err
			}
			return false, nil
		case data, ok := <-in:
			if !ok {
				finish()
				return true, nil
			}
			// A write to a socket that went away fails; the reader sees it
			// too.
			_, _ = conn.Write(data)
		}
	}
}
