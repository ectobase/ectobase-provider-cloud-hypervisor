// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package console carries a machine's serial console. cloud-hypervisor
// serves the serial port on a unix socket: it buffers output (1 MiB) while
// no client is connected and replays it to the next one, a new connection
// replaces the current one, and the socket closes when the VM shuts down
// and comes back when it boots. So Pump reconnects across power cycles.
package console

import (
	"context"
	"net"
	"slices"
	"sync"
	"time"
)

// retry is how often Pump redials a socket that is gone.
const retry = 200 * time.Millisecond

// drain is how long Pump waits at its end until the VMM took the input. One
// that runs takes it at once.
const drain = time.Second

// maxOutput is how much Output keeps: as much as cloud-hypervisor replays.
const maxOutput = 1 << 20

// Output is what a guest printed and the caller did not take yet. Beyond 1 MiB
// the oldest is dropped, so a caller that does not read never holds up the
// guest.
type Output struct {
	mu   sync.Mutex
	data []byte
	more chan struct{}
}

// NewOutput returns an empty Output.
func NewOutput() *Output { return &Output{more: make(chan struct{}, 1)} }

// Add adds b. It never blocks.
func (o *Output) Add(b []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.data = append(o.data, b...)
	o.data = o.data[max(0, len(o.data)-maxOutput):]
	select {
	case o.more <- struct{}{}:
	default:
	}
}

// Next waits for output and takes all of it; nil once ctx ended.
func (o *Output) Next(ctx context.Context) []byte {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-o.more:
		}
		o.mu.Lock()
		b := o.data
		o.data = nil
		o.mu.Unlock()
		if len(b) > 0 { // else the Next before took it already
			return b
		}
	}
}

// inputRate, in bytes a second, and inputBurst bound what a VM gets typed.
const (
	inputRate  = 16 << 10
	inputBurst = 32 << 10
)

// Pace is the pace of the input of one VM, over all its sessions, one after
// another. The zero value is ready.
//
// cloud-hypervisor 55 keeps what the guest did not read yet in a queue without
// a limit, and dies once about 192 KiB wait there (its issue 9174). A guest that
// reads is faster than this pace. It can go when our pin has a release with the
// fix.
type Pace struct {
	idle time.Time // when the VM is owed its full burst again
}

// wait waits until n more bytes may go to the VM, or ctx ends.
func (p *Pace) wait(ctx context.Context, n int) error {
	now := time.Now()
	if p.idle.Before(now) {
		p.idle = now
	}
	p.idle = p.idle.Add(time.Duration(n) * time.Second / inputRate)
	t := time.NewTimer(p.idle.Sub(now) - inputBurst*time.Second/inputRate)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// maxPending is how much input Pump keeps while the VM is off; the rest
// is dropped.
const maxPending = 64 << 10

// Pump carries the console of the serial socket at path: in is written to
// the guest at pace, the guest's output goes to out. It redials while the
// socket is gone (the VM is off), keeping up to 64 KiB of input meanwhile for the
// guest that comes up. It returns when ctx ends or in is closed; out must not
// block, and is never called after Pump returned.
func Pump(ctx context.Context, path string, pace *Pace, in <-chan []byte, out func([]byte)) error {
	var pending []byte
	for {
		conn, done, err := dial(ctx, path, in, &pending)
		if done || err != nil {
			return err
		}
		done, err = pumpOnce(ctx, conn, pace, pending, in, out)
		pending = nil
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

// pumpOnce carries one connection, pending first, and closes it. done reports
// that the session ended (ctx, or in closed) rather than the socket. It returns
// only after its reader stopped, so out is never called afterwards. ctx's end
// fails a write that is blocked on a VMM that does not read.
func pumpOnce(ctx context.Context, conn net.Conn, pace *Pace, pending []byte, in <-chan []byte, out func([]byte)) (done bool, err error) {
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.SetWriteDeadline(time.Now()) })()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				out(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	// write writes data at pace. A write to a socket that went away fails; the
	// reader sees it too, and the rest is not for the next guest.
	write := func(data []byte) {
		for part := range slices.Chunk(data, 4096) {
			if pace.wait(ctx, len(part)) != nil {
				return
			}
			if _, err := conn.Write(part); err != nil {
				return
			}
		}
	}
	// finish ends our side and waits for the VMM to end its own, which it does
	// once it has read everything before: none of this session's input can
	// reach it later, when the next session is open.
	finish := func() {
		if c, ok := conn.(*net.UnixConn); ok {
			_ = c.CloseWrite()
		}
		_ = conn.SetReadDeadline(time.Now().Add(drain))
		<-stopped
	}
	write(pending)
	for {
		select {
		case <-ctx.Done():
			finish()
			return true, ctx.Err()
		case <-stopped:
			return false, nil // the socket ended: redial
		case data, ok := <-in:
			if !ok {
				finish()
				return true, nil
			}
			write(data)
		}
	}
}
