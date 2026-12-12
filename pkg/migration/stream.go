// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// cloud-hypervisor's migration framing (vm-migration/src/protocol.rs,
// v55): every Request is a 16-byte header {command u16 LE, 6 bytes of
// command headers, length u64 LE} and length bytes of payload; a Memory
// request's payload is its range table ({gpa u64, length u64} each), and
// the ranges' bytes follow it uncounted. Every Response is a 16-byte
// header {status u16 LE, 6 bytes of padding, length u64 LE} and length
// bytes of payload. The sender waits for each Response before its next
// Request.
const (
	headerLen = 16

	cmdStart          = 1
	cmdConfig         = 2
	cmdState          = 3
	cmdMemory         = 4
	cmdComplete       = 5
	cmdMemoryFd       = 7
	cmdCompletePaused = 8
	cmdPageFault      = 9

	statusOK    = 1
	statusError = 2

	// maxMemoryRun bounds the bytes of one Memory request (256 TiB).
	maxMemoryRun = 1 << 48
)

// ackGrace is how long the relay waits for the source VMM to end after it
// passed the target's OK on.
var ackGrace = 30 * time.Second

// Markers record a source relay's switchover durably. Forwarded runs
// before Complete goes to the target, Acked after the target's OK came
// back and before the VMM gets it. An error from Forwarded keeps Complete
// from the target; one from Acked keeps the OK from the VMM.
type Markers struct {
	Forwarded func() error
	Acked     func() error
	// Delivered, if set, runs once the OK is written to the VMM's
	// connection (its error is only the caller's concern).
	Delivered func() error
}

// SourceResult is how a source relay ended.
type SourceResult struct {
	// Forwarded: Complete went to the target, which resumes the guest on
	// it. Acked: the target's OK came back.
	Forwarded, Acked bool
	// Stranded: Complete was forwarded and no OK came back. The VMM's
	// connection is left open, so the source stays paused: closing it
	// would resume the guest there while the target may run it too.
	Stranded bool
	// Err is why the stream ended, if not by the VMM after the OK.
	Err error
}

// RelaySource carries a source VMM's migration stream (vmm) to the target
// (remote), reading cloud-hypervisor's framing so that it knows the
// switchover: it records Markers.Forwarded before it forwards Complete
// (or CompletePaused) and Markers.Acked after the target's OK, before the
// VMM gets it. Before Complete, any failure or anything it cannot parse
// ends both sides: the target resumes only on Complete. After it, the
// VMM's connection is never closed until the OK came back; without the
// OK, RelaySource returns Stranded and leaves vmm open, and the caller
// must keep it open.
func RelaySource(vmm, remote net.Conn, m Markers) SourceResult {
	r := &sourceRelay{vmm: vmm, remote: remote, m: m}
	reqs, resps := make(chan error, 1), make(chan error, 1)
	go func() { reqs <- r.requests() }()
	go func() { resps <- r.responses() }()
	closeBoth := func() {
		_ = vmm.Close()
		_ = remote.Close()
	}
	reqDone := false
	for {
		select {
		case err := <-reqs:
			reqDone = true
			switch r.abortPre() {
			case statePre:
				closeBoth()
				drain(resps)
				return r.result(err)
			case stateAcked:
				closeBoth()
				drain(resps)
				return r.result(nil)
			}
			// Committed: the VMM ended or wrote on after Complete. The
			// target's answer still decides; wait for it.
		case err := <-resps:
			switch r.abortPre() {
			case statePre:
				closeBoth()
				if !reqDone {
					drain(reqs)
				}
				return r.result(err)
			case stateCommitted:
				// No OK: the VMM's side stays open.
				_ = remote.Close()
				res := r.result(err)
				res.Stranded = true
				return res
			}
			// Acked: the OK is with the VMM. Let it end on its own.
			if !reqDone {
				select {
				case err := <-reqs:
					drain(nil, err)
				case <-time.After(ackGrace):
				}
			}
			closeBoth()
			return r.result(nil)
		}
	}
}

type relayState int

const (
	statePre relayState = iota
	stateCommitted
	stateAcked
)

type sourceRelay struct {
	vmm, remote net.Conn
	m           Markers

	mu      sync.Mutex
	st      relayState
	aborted bool
}

func (r *sourceRelay) state() relayState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st
}

// abortPre keeps a Complete not yet recorded from the target, atomically
// with reading the state: it aborts only before Complete, and returns the
// state it found. A Complete being recorded meanwhile is waited for (the
// commit holds the lock), and then counts as forwarded.
func (r *sourceRelay) abortPre() relayState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st == statePre {
		r.aborted = true
	}
	return r.st
}

func (r *sourceRelay) result(err error) SourceResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return SourceResult{Forwarded: r.st >= stateCommitted, Acked: r.st == stateAcked, Err: err}
}

// commit records Complete's forwarding; an error when the relay was aborted
// or the record failed, and then Complete is not forwarded.
func (r *sourceRelay) commit() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.aborted {
		return errors.New("migration relay: ended before Complete")
	}
	if err := r.m.Forwarded(); err != nil {
		return fmt.Errorf("migration relay: recording complete-forwarded: %w", err)
	}
	r.st = stateCommitted
	return nil
}

// requests carries the VMM's requests to the target, frame by frame.
func (r *sourceRelay) requests() error {
	in := bufio.NewReaderSize(r.vmm, 64<<10)
	hdr := make([]byte, headerLen)
	for {
		if _, err := io.ReadFull(in, hdr); err != nil {
			return fmt.Errorf("migration relay: reading the VMM: %w", err)
		}
		cmd, length := binary.LittleEndian.Uint16(hdr), binary.LittleEndian.Uint64(hdr[8:])
		switch cmd {
		case cmdStart, cmdConfig, cmdState:
			if err := r.forward(hdr, in, length); err != nil {
				return err
			}
		case cmdMemory:
			if err := r.memory(hdr, in, length); err != nil {
				return err
			}
		case cmdComplete, cmdCompletePaused:
			if length != 0 {
				return fmt.Errorf("migration relay: Complete with a payload of %d bytes", length)
			}
			if err := r.commit(); err != nil {
				return err
			}
			if _, err := r.remote.Write(hdr); err != nil {
				return fmt.Errorf("migration relay: forwarding Complete: %w", err)
			}
			// Nothing follows Complete; carry whatever does, and its end.
			_, err := io.Copy(r.remote, in)
			return err
		default:
			return fmt.Errorf("migration relay: unexpected migration command %d", cmd)
		}
	}
}

// forward writes hdr and the length bytes after it to the target.
func (r *sourceRelay) forward(hdr []byte, in *bufio.Reader, length uint64) error {
	if _, err := r.remote.Write(hdr); err != nil {
		return fmt.Errorf("migration relay: writing to the target: %w", err)
	}
	if length > 0 {
		if _, err := io.CopyN(r.remote, in, int64(min(length, 1<<62))); err != nil {
			return fmt.Errorf("migration relay: %w", err)
		}
	}
	return nil
}

// memory carries a Memory request: its range table, then the ranges'
// bytes.
func (r *sourceRelay) memory(hdr []byte, in *bufio.Reader, length uint64) error {
	if length%16 != 0 || length == 0 {
		return fmt.Errorf("migration relay: a memory range table of %d bytes", length)
	}
	if _, err := r.remote.Write(hdr); err != nil {
		return fmt.Errorf("migration relay: writing to the target: %w", err)
	}
	var total uint64
	buf := make([]byte, 64<<10)
	for left := length; left > 0; {
		chunk := buf[:min(left, uint64(len(buf)))]
		if _, err := io.ReadFull(in, chunk); err != nil {
			return fmt.Errorf("migration relay: reading the VMM: %w", err)
		}
		for i := 0; i < len(chunk); i += 16 {
			n := binary.LittleEndian.Uint64(chunk[i+8:])
			if n > maxMemoryRun || total+n > maxMemoryRun {
				return errors.New("migration relay: a memory request beyond 256 TiB")
			}
			total += n
		}
		if _, err := r.remote.Write(chunk); err != nil {
			return fmt.Errorf("migration relay: writing to the target: %w", err)
		}
		left -= uint64(len(chunk))
	}
	if _, err := io.CopyN(r.remote, in, int64(total)); err != nil {
		return fmt.Errorf("migration relay: %w", err)
	}
	return nil
}

// responses carries the target's responses to the VMM. The first after
// Complete is Complete's: it is recorded before the VMM gets it.
func (r *sourceRelay) responses() error {
	in := bufio.NewReaderSize(r.remote, 64<<10)
	hdr := make([]byte, headerLen)
	for {
		if _, err := io.ReadFull(in, hdr); err != nil {
			return fmt.Errorf("migration relay: reading the target: %w", err)
		}
		status, length := binary.LittleEndian.Uint16(hdr), binary.LittleEndian.Uint64(hdr[8:])
		if status != statusOK && status != statusError {
			return fmt.Errorf("migration relay: unexpected response status %d", status)
		}
		if r.state() == stateCommitted {
			if status != statusOK || length != 0 {
				return fmt.Errorf("migration relay: the target refused Complete (status %d)", status)
			}
			if err := r.ack(); err != nil {
				return err
			}
			if _, err := r.vmm.Write(hdr); err != nil {
				return fmt.Errorf("migration relay: passing the OK on: %w", err)
			}
			if r.m.Delivered != nil {
				_ = r.m.Delivered()
			}
			_, err := io.Copy(r.vmm, in)
			return err
		}
		if _, err := r.vmm.Write(hdr); err != nil {
			return fmt.Errorf("migration relay: writing to the VMM: %w", err)
		}
		if length > 0 {
			if _, err := io.CopyN(r.vmm, in, int64(min(length, 1<<62))); err != nil {
				return fmt.Errorf("migration relay: %w", err)
			}
		}
	}
}

// ack records the target's OK to Complete.
func (r *sourceRelay) ack() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.m.Acked(); err != nil {
		return fmt.Errorf("migration relay: recording complete-acked: %w", err)
	}
	r.st = stateAcked
	return nil
}

// drain waits for a carrying goroutine's end, whose error no longer
// matters, or takes errs that came already.
func drain(c <-chan error, _ ...error) {
	if c == nil {
		return
	}
	if err := <-c; err != nil {
		return // the stream ended already: its error no longer matters
	}
}
