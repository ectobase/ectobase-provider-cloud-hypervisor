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
// when the session ends.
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
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.busy, id)
	}, true
}

// Pump carries the console of the serial socket at path: in is written to
// the guest, the guest's output goes to out. It redials while the socket
// is gone (the VM is off). It returns when ctx ends, in is closed, or out
// fails.
func Pump(ctx context.Context, path string, in <-chan []byte, out func([]byte) error) error {
	for {
		conn, err := dial(ctx, path)
		if err != nil {
			return err
		}
		done, err := pumpOnce(ctx, conn, in, out)
		_ = conn.Close()
		if done || err != nil {
			return err
		}
	}
}

func dial(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	for {
		conn, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retry):
		}
	}
}

// pumpOnce carries one connection. done reports that the session ended
// (ctx, in closed or out failed) rather than the socket.
func pumpOnce(ctx context.Context, conn net.Conn, in <-chan []byte, out func([]byte) error) (done bool, err error) {
	outErr := make(chan error, 1)
	go func() {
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
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case err := <-outErr:
			if err != nil {
				return true, err
			}
			return false, nil
		case data, ok := <-in:
			if !ok {
				return true, nil
			}
			// A write to a socket that went away fails; the reader sees it too.
			_, _ = conn.Write(data)
		}
	}
}
