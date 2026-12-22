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

	// vmmProtocolVersion is the migration protocol version that
	// cloud-hypervisor v55.0.0, the pinned VMM, sends in Start's first two
	// command-header bytes. A target relay receives no other.
	vmmProtocolVersion = 0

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
	return forwardFrame(r.remote, hdr, in, length)
}

// memory carries a Memory request: its range table, then the ranges'
// bytes.
func (r *sourceRelay) memory(hdr []byte, in *bufio.Reader, length uint64) error {
	return forwardMemory(r.remote, hdr, in, length)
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

// TargetMarkers record a target relay's paused completion durably.
type TargetMarkers struct {
	// ReceivedPaused runs once the target VMM answered OK to the paused
	// completion, so that it holds the guest's whole state, paused, and
	// before that OK goes to the source. An error keeps the OK from the
	// source, which then holds its frozen VMM (its relay is stranded).
	ReceivedPaused func() error
}

// TargetResult is how a target relay's stream ended.
type TargetResult struct {
	// Completed: the paused completion went to the VMM. ReceivedPaused:
	// the VMM's OK to it came back and was recorded.
	Completed, ReceivedPaused bool
	// Err is why the stream ended, if not by the VMM after its answer to
	// the completion.
	Err error
}

// RelayTarget carries a source's migration stream (src) to the target VMM
// (vmm), parsing and validating cloud-hypervisor's framing, so that the
// target receives the guest paused: a well-formed Complete is forwarded as
// CompletePaused, and the VMM restores the guest without running it. Only
// MachineRuntime.Promote resumes it.
//
// It fails closed. The stream must open with a Start of the pinned VMM's
// protocol version, carry only Config, Memory and State requests with
// empty command headers, and end in a Complete (or CompletePaused) without
// a payload, after State. Anything else, before the completion went to
// the VMM, aborts the receive: both connections are closed, nothing more
// goes to the VMM, and a Complete is never forwarded in place of
// CompletePaused. A source whose relay forwarded its Complete then hears
// no OK: its VMM stays frozen, and the attempt's outcome waits for
// evidence.
//
// Once the completion went to the VMM, the source's side no longer
// matters: the relay reads the VMM's answer to it whatever becomes of the
// source (cloud-hypervisor shuts a received VM down when that answer
// cannot be written), records ReceivedPaused on an OK, and only then
// passes the OK on.
func RelayTarget(src, vmm net.Conn, m TargetMarkers) TargetResult {
	r := &targetStream{src: src, vmm: vmm, m: m}
	reqs, resps := make(chan error, 1), make(chan error, 1)
	go func() { reqs <- r.requests() }()
	go func() { resps <- r.responses() }()
	closeBoth := func() {
		_ = src.Close()
		_ = vmm.Close()
	}
	select {
	case err := <-reqs:
		if !r.completed() {
			closeBoth()
			drain(resps)
			return r.result(err)
		}
		// The completion is with the VMM: its answer decides.
		err = <-resps
		closeBoth()
		return r.result(err)
	case err := <-resps:
		closeBoth()
		drain(reqs)
		return r.result(err)
	}
}

type targetStream struct {
	src, vmm net.Conn
	m        TargetMarkers

	mu sync.Mutex
	// sent counts the requests forwarded to the VMM; completion is the
	// number of the completion among them (0 before it). Each request
	// gets exactly one response, in order.
	sent, completion int
	received         bool
}

func (r *targetStream) completed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.completion != 0
}

func (r *targetStream) result(err error) TargetResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := TargetResult{Completed: r.completion != 0, ReceivedPaused: r.received}
	if !r.received {
		res.Err = err
	}
	return res
}

// count notes one more request going to the VMM, the completion when
// complete is set, and returns its number.
func (r *targetStream) count(complete bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent++
	if complete {
		r.completion = r.sent
	}
	return r.sent
}

// requests carries the source's requests to the VMM, frame by frame, up
// to and including the completion.
func (r *targetStream) requests() error {
	in := bufio.NewReaderSize(r.src, 64<<10)
	hdr := make([]byte, headerLen)
	started, stated := false, false
	for {
		if _, err := io.ReadFull(in, hdr); err != nil {
			return fmt.Errorf("migration relay: reading the source: %w", err)
		}
		cmd, length := binary.LittleEndian.Uint16(hdr), binary.LittleEndian.Uint64(hdr[8:])
		if err := checkHeaders(cmd, hdr); err != nil {
			return err
		}
		switch {
		case cmd == cmdStart:
			if started || length != 0 {
				return fmt.Errorf("migration relay: an unexpected Start (started %v, a payload of %d bytes)", started, length)
			}
			started = true
		case !started:
			return fmt.Errorf("migration relay: migration command %d before Start", cmd)
		}
		switch cmd {
		case cmdStart, cmdConfig, cmdState:
			r.count(false)
			if err := forwardFrame(r.vmm, hdr, in, length); err != nil {
				return err
			}
			stated = stated || cmd == cmdState
		case cmdMemory:
			r.count(false)
			if err := forwardMemory(r.vmm, hdr, in, length); err != nil {
				return err
			}
		case cmdComplete, cmdCompletePaused:
			if length != 0 {
				return fmt.Errorf("migration relay: a malformed completion (command %d with a payload of %d bytes)", cmd, length)
			}
			if !stated {
				return fmt.Errorf("migration relay: a completion (command %d) before State", cmd)
			}
			// The paused completion: the VMM restores the guest and runs
			// nothing until Promote resumes it.
			paused := make([]byte, headerLen)
			binary.LittleEndian.PutUint16(paused, cmdCompletePaused)
			r.count(true)
			if _, err := r.vmm.Write(paused); err != nil {
				return fmt.Errorf("migration relay: forwarding the paused completion: %w", err)
			}
			// Nothing follows the completion: what the source sends on is
			// not the VMM's.
			_, err := io.Copy(io.Discard, in)
			return err
		default:
			return fmt.Errorf("migration relay: unexpected migration command %d", cmd)
		}
	}
}

// checkHeaders validates a request's command headers (bytes 2–8): Start's
// first two carry the sender's protocol version, which must be the pinned
// VMM's; every other byte is zero.
func checkHeaders(cmd uint16, hdr []byte) error {
	headers := hdr[2:8]
	if cmd == cmdStart {
		if v := binary.LittleEndian.Uint16(headers); v != vmmProtocolVersion {
			return fmt.Errorf("migration relay: the source speaks migration protocol version %d, not %d", v, vmmProtocolVersion)
		}
		headers = headers[2:]
	}
	for _, b := range headers {
		if b != 0 {
			return fmt.Errorf("migration relay: migration command %d with command headers %x", cmd, hdr[2:8])
		}
	}
	return nil
}

// responses carries the VMM's responses to the source. The completion's
// is recorded (ReceivedPaused) before the source gets it; after it the VMM
// is read to its end, whatever becomes of the source.
func (r *targetStream) responses() error {
	in := bufio.NewReaderSize(r.vmm, 64<<10)
	hdr := make([]byte, headerLen)
	for n := 1; ; n++ {
		if _, err := io.ReadFull(in, hdr); err != nil {
			return fmt.Errorf("migration relay: reading the target VMM: %w", err)
		}
		status, length := binary.LittleEndian.Uint16(hdr), binary.LittleEndian.Uint64(hdr[8:])
		if status != statusOK && status != statusError {
			return fmt.Errorf("migration relay: unexpected response status %d", status)
		}
		r.mu.Lock()
		completion, sent := r.completion, r.sent
		r.mu.Unlock()
		if n > sent {
			return fmt.Errorf("migration relay: the target VMM answered request %d, of %d sent", n, sent)
		}
		if n != completion {
			if err := forwardFrame(r.src, hdr, in, length); err != nil {
				return err
			}
			continue
		}
		if status != statusOK || length != 0 {
			// Forwarded as it is: the source hears the refusal.
			_ = forwardFrame(r.src, hdr, in, length)
			return fmt.Errorf("migration relay: the target VMM refused the paused completion (status %d)", status)
		}
		if err := r.m.ReceivedPaused(); err != nil {
			// The VMM wrote its answer: closing its side now harms nothing.
			return fmt.Errorf("migration relay: recording received-paused: %w", err)
		}
		r.mu.Lock()
		r.received = true
		r.mu.Unlock()
		// The source may be gone: the guest is here, paused, either way.
		_, _ = r.src.Write(hdr)
		_, _ = io.Copy(io.Discard, in)
		return nil
	}
}

// forwardFrame writes hdr and the length bytes after it in in to w.
func forwardFrame(w io.Writer, hdr []byte, in io.Reader, length uint64) error {
	if _, err := w.Write(hdr); err != nil {
		return fmt.Errorf("migration relay: %w", err)
	}
	if length > 0 {
		if _, err := io.CopyN(w, in, int64(min(length, 1<<62))); err != nil {
			return fmt.Errorf("migration relay: %w", err)
		}
	}
	return nil
}

// forwardMemory carries a Memory request to w: its range table, then the
// ranges' bytes.
func forwardMemory(w io.Writer, hdr []byte, in io.Reader, length uint64) error {
	if length%16 != 0 || length == 0 {
		return fmt.Errorf("migration relay: a memory range table of %d bytes", length)
	}
	if _, err := w.Write(hdr); err != nil {
		return fmt.Errorf("migration relay: %w", err)
	}
	var total uint64
	buf := make([]byte, 64<<10)
	for left := length; left > 0; {
		chunk := buf[:min(left, uint64(len(buf)))]
		if _, err := io.ReadFull(in, chunk); err != nil {
			return fmt.Errorf("migration relay: %w", err)
		}
		for i := 0; i < len(chunk); i += 16 {
			n := binary.LittleEndian.Uint64(chunk[i+8:])
			if n > maxMemoryRun || total+n > maxMemoryRun {
				return errors.New("migration relay: a memory request beyond 256 TiB")
			}
			total += n
		}
		if _, err := w.Write(chunk); err != nil {
			return fmt.Errorf("migration relay: %w", err)
		}
		left -= uint64(len(chunk))
	}
	if _, err := io.CopyN(w, in, int64(total)); err != nil {
		return fmt.Errorf("migration relay: %w", err)
	}
	return nil
}
