// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// frame is a migration Request (or Response) header and its payload.
func frame(code uint16, length uint64, payload ...[]byte) []byte {
	b := make([]byte, headerLen)
	binary.LittleEndian.PutUint16(b, code)
	binary.LittleEndian.PutUint64(b[8:], length)
	for _, p := range payload {
		b = append(b, p...)
	}
	return b
}

// memoryFrame is a Memory request: its range table, then the ranges'
// bytes, which the request's length does not count.
func memoryFrame(ranges ...[]byte) []byte {
	var table, data []byte
	for i, r := range ranges {
		e := make([]byte, 16)
		binary.LittleEndian.PutUint64(e, uint64(i)<<20)
		binary.LittleEndian.PutUint64(e[8:], uint64(len(r)))
		table = append(table, e...)
		data = append(data, r...)
	}
	return frame(cmdMemory, uint64(len(table)), table, data)
}

var (
	respOK  = frame(statusOK, 0)
	respErr = frame(statusError, 0)
)

// markers records the relay's markers in memory, in order.
type markers struct {
	forwarded atomic.Bool
	acked     atomic.Bool
	delivered atomic.Bool
	// gate, when set, holds Forwarded until it is closed.
	gate     chan struct{}
	failWith error
}

func (m *markers) Markers() Markers {
	return Markers{
		Forwarded: func() error {
			if m.gate != nil {
				<-m.gate
			}
			if m.failWith != nil {
				return m.failWith
			}
			m.forwarded.Store(true)
			return nil
		},
		Acked: func() error {
			m.acked.Store(true)
			return nil
		},
		Delivered: func() error {
			m.delivered.Store(true)
			return nil
		},
	}
}

// relayPair runs RelaySource between two pipes: the test plays the
// source VMM on vmm and the target on remote.
func relayPair(t *testing.T, m *markers) (vmm, remote net.Conn, done <-chan SourceResult) {
	t.Helper()
	vmmSide, relayVMM := net.Pipe()
	relayRemote, remoteSide := net.Pipe()
	ch := make(chan SourceResult, 1)
	go func() { ch <- RelaySource(relayVMM, relayRemote, m.Markers()) }()
	t.Cleanup(func() {
		_ = vmmSide.Close()
		_ = remoteSide.Close()
		_ = relayVMM.Close()
		_ = relayRemote.Close()
	})
	return vmmSide, remoteSide, ch
}

// exchange writes a request on vmm, reads it back on remote, answers
// resp, and reads the answer on vmm.
func exchange(t *testing.T, vmm, remote net.Conn, req, resp []byte) {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, err := vmm.Write(req)
		errc <- err
	}()
	got := make([]byte, len(req))
	if _, err := io.ReadFull(remote, got); err != nil {
		t.Fatalf("the target reading: %v", err)
	}
	if !bytes.Equal(got, req) {
		t.Fatalf("the target read %x, want %x", got, req)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	go func() {
		_, err := remote.Write(resp)
		errc <- err
	}()
	ans := make([]byte, len(resp))
	if _, err := io.ReadFull(vmm, ans); err != nil {
		t.Fatalf("the VMM reading: %v", err)
	}
	if !bytes.Equal(ans, resp) {
		t.Fatalf("the VMM read %x, want %x", ans, resp)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

// precopy runs a migration up to the State request.
func precopy(t *testing.T, vmm, remote net.Conn) {
	t.Helper()
	exchange(t, vmm, remote, frame(cmdStart, 0), respOK)
	exchange(t, vmm, remote, frame(cmdConfig, 5, []byte("conf!")), respOK)
	exchange(t, vmm, remote, memoryFrame(bytes.Repeat([]byte("a"), 70000), []byte("bc")), respOK)
	exchange(t, vmm, remote, memoryFrame([]byte("d")), respOK)
	exchange(t, vmm, remote, frame(cmdState, 3, []byte("sta")), respOK)
}

// stillOpen reports whether c neither ends nor yields data within d.
func stillOpen(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	_, err := c.Read(make([]byte, 1))
	return errors.Is(err, os.ErrDeadlineExceeded)
}

func result(t *testing.T, done <-chan SourceResult) SourceResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("RelaySource did not return")
		return SourceResult{}
	}
}

func TestRelaySourceRecordsTheSwitchover(t *testing.T) {
	for _, complete := range []uint16{cmdComplete, cmdCompletePaused} {
		m := &markers{}
		vmm, remote, done := relayPair(t, m)
		precopy(t, vmm, remote)
		if m.forwarded.Load() {
			t.Fatal("complete-forwarded before Complete")
		}
		go func() { _, _ = vmm.Write(frame(complete, 0)) }()
		got := make([]byte, headerLen)
		if _, err := io.ReadFull(remote, got); err != nil {
			t.Fatal(err)
		}
		// Complete reaches the target only once it is recorded.
		if !m.forwarded.Load() {
			t.Fatal("Complete reached the target before complete-forwarded was recorded")
		}
		if m.acked.Load() {
			t.Fatal("complete-acked before the target answered")
		}
		go func() { _, _ = remote.Write(respOK) }()
		ans := make([]byte, headerLen)
		if _, err := io.ReadFull(vmm, ans); err != nil {
			t.Fatal(err)
		}
		// The OK reaches the VMM only once it is recorded.
		if !m.acked.Load() || !bytes.Equal(ans, respOK) {
			t.Fatalf("the VMM got %x, complete-acked %v", ans, m.acked.Load())
		}
		_ = vmm.Close() // the VMM is done
		r := result(t, done)
		if !r.Forwarded || !r.Acked || r.Stranded || r.Err != nil {
			t.Fatalf("result %+v", r)
		}
	}
}

func TestRelaySourceKeepsTheVMMWaitingWhenTheAnswerIsLost(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	go func() { _, _ = vmm.Write(frame(cmdComplete, 0)) }()
	if _, err := io.ReadFull(remote, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	// The network side fails before the answer.
	_ = remote.Close()
	r := result(t, done)
	if !r.Forwarded || r.Acked || !r.Stranded || r.Err == nil {
		t.Fatalf("result %+v", r)
	}
	if m.acked.Load() {
		t.Fatal("complete-acked without an answer")
	}
	// The VMM's connection stays open: its source stays paused, waiting.
	if !stillOpen(vmm, 500*time.Millisecond) {
		t.Fatal("the VMM's connection ended after Complete was forwarded")
	}
}

func TestRelaySourceKeepsTheVMMWaitingOnARefusal(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	go func() { _, _ = vmm.Write(frame(cmdComplete, 0)) }()
	if _, err := io.ReadFull(remote, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	// The target answers Complete with an error: it may have resumed in
	// part. The source must not resume on its own.
	go func() { _, _ = remote.Write(respErr) }()
	r := result(t, done)
	if !r.Forwarded || r.Acked || !r.Stranded {
		t.Fatalf("result %+v", r)
	}
	if !stillOpen(vmm, 500*time.Millisecond) {
		t.Fatal("the VMM got an answer or an end after a refused Complete")
	}
}

func TestRelaySourceRecordsTheAnswerAfterTheVMMDied(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	go func() {
		_, _ = vmm.Write(frame(cmdComplete, 0))
		_ = vmm.Close() // the VMM is killed right after
	}()
	if _, err := io.ReadFull(remote, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	go func() { _, _ = remote.Write(respOK) }()
	r := result(t, done)
	if !r.Forwarded || !r.Acked {
		t.Fatalf("result %+v: the target's answer was not recorded", r)
	}
}

func TestRelaySourceEndsBothSidesBeforeComplete(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	exchange(t, vmm, remote, frame(cmdStart, 0), respOK)
	_ = remote.Close()
	r := result(t, done)
	if r.Forwarded || r.Stranded || r.Err == nil {
		t.Fatalf("result %+v", r)
	}
	if _, err := vmm.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("the VMM's connection: %v, want its end", err)
	}
}

func TestRelaySourceRefusesWhatItCannotParse(t *testing.T) {
	for name, tt := range map[string]struct {
		req []byte
		// partial: the request's start may reach the target before the
		// relay finds the error (a cut before Complete is harmless).
		partial bool
	}{
		"MemoryFd":          {req: frame(cmdMemoryFd, 4, []byte("slot"))},
		"PageFault":         {req: frame(cmdPageFault, 16, make([]byte, 16))},
		"Invalid":           {req: frame(0, 0)},
		"unknown":           {req: frame(42, 0)},
		"Complete, length":  {req: frame(cmdComplete, 1, []byte("x"))},
		"a ragged table":    {req: frame(cmdMemory, 15, make([]byte, 15))},
		"a huge memory run": {req: frame(cmdMemory, 16, binary.LittleEndian.AppendUint64(make([]byte, 8), 1<<62)), partial: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &markers{}
			vmm, remote, done := relayPair(t, m)
			exchange(t, vmm, remote, frame(cmdStart, 0), respOK)
			go func() { _, _ = vmm.Write(tt.req) }()
			got, err := io.ReadAll(remote)
			if (len(got) != 0 && !tt.partial) || len(got) >= len(tt.req) {
				t.Fatalf("the target got %x, %v", got, err)
			}
			r := result(t, done)
			if r.Forwarded || r.Err == nil {
				t.Fatalf("result %+v", r)
			}
		})
	}
}

func TestRelaySourceDoesNotForwardAnUnrecordedComplete(t *testing.T) {
	m := &markers{failWith: errors.New("disk full")}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	go func() { _, _ = vmm.Write(frame(cmdComplete, 0)) }()
	if got, err := io.ReadAll(remote); len(got) != 0 {
		t.Fatalf("the target got %x, %v: want nothing and the end", got, err)
	}
	r := result(t, done)
	if r.Forwarded || r.Stranded || r.Err == nil {
		t.Fatalf("result %+v", r)
	}
	// Nothing was forwarded: the VMM may resume, so its connection ends.
	if stillOpen(vmm, 200*time.Millisecond) {
		t.Fatal("the VMM's connection stayed open")
	}
}

func TestRelaySourceRecordsTheDelivery(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	exchangeComplete := func() {
		go func() { _, _ = vmm.Write(frame(cmdComplete, 0)) }()
		if _, err := io.ReadFull(remote, make([]byte, headerLen)); err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = remote.Write(respOK) }()
		if _, err := io.ReadFull(vmm, make([]byte, headerLen)); err != nil {
			t.Fatal(err)
		}
	}
	exchangeComplete()
	deadline := time.Now().Add(5 * time.Second)
	for !m.delivered.Load() {
		if time.Now().After(deadline) {
			t.Fatal("complete-delivered was never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = vmm.Close()
	if r := result(t, done); !r.Acked {
		t.Fatalf("result %+v", r)
	}
}

func TestRelaySourceTakesACompleteSplitAcrossWrites(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	go func() {
		c := frame(cmdComplete, 0)
		_, _ = vmm.Write(c[:3])
		time.Sleep(100 * time.Millisecond)
		_, _ = vmm.Write(c[3:9])
		time.Sleep(100 * time.Millisecond)
		_, _ = vmm.Write(c[9:])
	}()
	got := make([]byte, headerLen)
	if _, err := io.ReadFull(remote, got); err != nil {
		t.Fatal(err)
	}
	if !m.forwarded.Load() || !bytes.Equal(got, frame(cmdComplete, 0)) {
		t.Fatalf("the target got %x; complete-forwarded %v", got, m.forwarded.Load())
	}
	go func() { _, _ = remote.Write(respOK) }()
	if _, err := io.ReadFull(vmm, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	_ = vmm.Close()
	if r := result(t, done); !r.Forwarded || !r.Acked {
		t.Fatalf("result %+v", r)
	}
}

func TestRelaySourceEndsOnAnUnexpectedResponse(t *testing.T) {
	m := &markers{}
	vmm, remote, done := relayPair(t, m)
	exchange(t, vmm, remote, frame(cmdStart, 0), respOK)
	go func() { _, _ = vmm.Write(frame(cmdConfig, 2, []byte("{}"))) }()
	if _, err := io.ReadFull(remote, make([]byte, headerLen+2)); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = remote.Write(frame(7, 0)) }()
	if got, err := io.ReadAll(vmm); len(got) != 0 {
		t.Fatalf("the VMM got %x, %v: want nothing and the end", got, err)
	}
	r := result(t, done)
	if r.Forwarded || r.Stranded || r.Err == nil {
		t.Fatalf("result %+v", r)
	}
}

// A network failure while Complete is being recorded: once the record
// stands, Complete counts as forwarded, and the VMM's side stays open.
func TestRelaySourceFailureDuringTheCommit(t *testing.T) {
	m := &markers{gate: make(chan struct{})}
	vmm, remote, done := relayPair(t, m)
	precopy(t, vmm, remote)
	go func() { _, _ = vmm.Write(frame(cmdComplete, 0)) }()
	time.Sleep(100 * time.Millisecond) // the relay is in Forwarded
	_ = remote.Close()
	time.Sleep(100 * time.Millisecond)
	close(m.gate)
	r := result(t, done)
	if !r.Forwarded || !r.Stranded {
		t.Fatalf("result %+v", r)
	}
	if !stillOpen(vmm, 500*time.Millisecond) {
		t.Fatal("the VMM's connection ended after Complete was recorded")
	}
}

// targetPair runs RelayTarget between two pipes: the test plays the
// source on src and the target VMM on vmm. received records
// ReceivedPaused; gate, when set, holds it until closed; failWith fails it.
type targetMarkers struct {
	received atomic.Bool
	gate     chan struct{}
	failWith error
}

func targetPair(t *testing.T, m *targetMarkers) (src, vmm net.Conn, done <-chan TargetResult) {
	t.Helper()
	srcSide, relaySrc := net.Pipe()
	relayVMM, vmmSide := net.Pipe()
	ch := make(chan TargetResult, 1)
	go func() {
		ch <- RelayTarget(relaySrc, relayVMM, TargetMarkers{ReceivedPaused: func() error {
			if m.gate != nil {
				<-m.gate
			}
			if m.failWith != nil {
				return m.failWith
			}
			m.received.Store(true)
			return nil
		}})
	}()
	t.Cleanup(func() {
		_ = srcSide.Close()
		_ = vmmSide.Close()
		_ = relaySrc.Close()
		_ = relayVMM.Close()
	})
	return srcSide, vmmSide, ch
}

func targetResult(t *testing.T, done <-chan TargetResult) TargetResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("RelayTarget did not return")
		return TargetResult{}
	}
}

// startFrame is Start with protocol version v in its command headers.
func startFrame(v uint16) []byte {
	b := frame(cmdStart, 0)
	binary.LittleEndian.PutUint16(b[2:], v)
	return b
}

// withHeaders is req with its command headers' byte i set.
func withHeaders(req []byte, i int) []byte {
	b := bytes.Clone(req)
	b[2+i] = 0xff
	return b
}

func TestRelayTargetRewritesCompleteToCompletePaused(t *testing.T) {
	for _, complete := range []uint16{cmdComplete, cmdCompletePaused} {
		m := &targetMarkers{gate: make(chan struct{})}
		src, vmm, done := targetPair(t, m)
		precopy(t, src, vmm)
		go func() { _, _ = src.Write(frame(complete, 0)) }()
		got := make([]byte, headerLen)
		if _, err := io.ReadFull(vmm, got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, frame(cmdCompletePaused, 0)) {
			t.Fatalf("command %d reached the VMM as %x, want CompletePaused", complete, got)
		}
		go func() { _, _ = vmm.Write(respOK) }()
		// The OK reaches the source only once ReceivedPaused is recorded.
		if !stillOpen(src, 300*time.Millisecond) {
			t.Fatal("the source heard the OK before received-paused was recorded")
		}
		close(m.gate)
		ans := make([]byte, headerLen)
		if _, err := io.ReadFull(src, ans); err != nil || !bytes.Equal(ans, respOK) || !m.received.Load() {
			t.Fatalf("the source got %x, %v; received-paused %v", ans, err, m.received.Load())
		}
		_ = vmm.Close() // the VMM is done
		if r := targetResult(t, done); !r.Completed || !r.ReceivedPaused || r.Err != nil {
			t.Fatalf("result %+v", r)
		}
	}
}

// Spec #63: anything the relay cannot validate aborts the receive before a
// completion reaches the VMM; nothing is recorded, and the source hears no
// OK (its relay, past its own Complete, is stranded: the source stays
// frozen).
func TestRelayTargetFailsClosed(t *testing.T) {
	for name, tt := range map[string]struct {
		// pre are the requests the VMM receives and answers first.
		pre [][]byte
		req []byte
		// partial: the request's start may reach the VMM before the relay
		// finds the error (never a completion).
		partial bool
	}{
		"an unknown completion command":       {pre: precopyReqs(), req: frame(6, 0)},
		"Complete with a payload":             {pre: precopyReqs(), req: frame(cmdComplete, 1, []byte("x"))},
		"Complete with command headers":       {pre: precopyReqs(), req: withHeaders(frame(cmdComplete, 0), 3)},
		"CompletePaused with a payload":       {pre: precopyReqs(), req: frame(cmdCompletePaused, 2, []byte("xy"))},
		"Complete before State":               {pre: [][]byte{frame(cmdStart, 0)}, req: frame(cmdComplete, 0)},
		"Complete before Start":               {req: frame(cmdComplete, 0)},
		"another protocol version":            {req: startFrame(1)},
		"Start with trailing command headers": {req: withHeaders(frame(cmdStart, 0), 4)},
		"a second Start":                      {pre: [][]byte{frame(cmdStart, 0)}, req: frame(cmdStart, 0)},
		"Config with command headers":         {pre: [][]byte{frame(cmdStart, 0)}, req: withHeaders(frame(cmdConfig, 1, []byte("c")), 0)},
		"MemoryFd":                            {pre: [][]byte{frame(cmdStart, 0)}, req: frame(cmdMemoryFd, 4, []byte("slot"))},
		"PageFault":                           {pre: [][]byte{frame(cmdStart, 0)}, req: frame(cmdPageFault, 16, make([]byte, 16))},
		"Invalid":                             {pre: [][]byte{frame(cmdStart, 0)}, req: frame(0, 0)},
		"a ragged table":                      {pre: [][]byte{frame(cmdStart, 0)}, req: frame(cmdMemory, 15, make([]byte, 15))},
		"a huge memory run":                   {pre: [][]byte{frame(cmdStart, 0)}, req: frame(cmdMemory, 16, binary.LittleEndian.AppendUint64(make([]byte, 8), 1<<62)), partial: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &targetMarkers{}
			src, vmm, done := targetPair(t, m)
			for _, req := range tt.pre {
				exchange(t, src, vmm, req, respOK)
			}
			go func() { _, _ = src.Write(tt.req) }()
			got, _ := io.ReadAll(vmm)
			if (len(got) != 0 && !tt.partial) || len(got) >= len(tt.req) {
				t.Fatalf("the VMM got %x", got)
			}
			for i := 0; i+2 <= len(got); i += headerLen {
				if c := binary.LittleEndian.Uint16(got[i:]); c == cmdComplete || c == cmdCompletePaused {
					t.Fatalf("a completion reached the VMM: %x", got)
				}
			}
			r := targetResult(t, done)
			if r.Completed || r.ReceivedPaused || r.Err == nil || m.received.Load() {
				t.Fatalf("result %+v, received-paused %v", r, m.received.Load())
			}
			if _, err := src.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("the source's connection: %v, want its end", err)
			}
		})
	}
}

// precopyReqs are precopy's requests.
func precopyReqs() [][]byte {
	return [][]byte{
		frame(cmdStart, 0), frame(cmdConfig, 5, []byte("conf!")),
		memoryFrame(bytes.Repeat([]byte("a"), 70000), []byte("bc")), frame(cmdState, 3, []byte("sta")),
	}
}

func TestRelayTargetKeepsTheOKWhenTheRecordFails(t *testing.T) {
	m := &targetMarkers{failWith: errors.New("disk full")}
	src, vmm, done := targetPair(t, m)
	precopy(t, src, vmm)
	go func() { _, _ = src.Write(frame(cmdComplete, 0)) }()
	if _, err := io.ReadFull(vmm, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = vmm.Write(respOK) }()
	if n, err := io.ReadAll(src); len(n) != 0 {
		t.Fatalf("the source got %x, %v: an OK without received-paused", n, err)
	}
	if r := targetResult(t, done); !r.Completed || r.ReceivedPaused || r.Err == nil {
		t.Fatalf("result %+v", r)
	}
}

func TestRelayTargetPassesARefusedCompletionOn(t *testing.T) {
	m := &targetMarkers{}
	src, vmm, done := targetPair(t, m)
	precopy(t, src, vmm)
	go func() { _, _ = src.Write(frame(cmdComplete, 0)) }()
	if _, err := io.ReadFull(vmm, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = vmm.Write(respErr); _ = vmm.Close() }()
	ans := make([]byte, headerLen)
	if _, err := io.ReadFull(src, ans); err != nil || !bytes.Equal(ans, respErr) {
		t.Fatalf("the source got %x, %v", ans, err)
	}
	if r := targetResult(t, done); !r.Completed || r.ReceivedPaused || r.Err == nil || m.received.Load() {
		t.Fatalf("result %+v", r)
	}
}

// A source that sends its completion before State's answer arrived: the
// relay matches each answer to its request, so State's OK is not taken for
// the completion's.
func TestRelayTargetMatchesAnswersToRequests(t *testing.T) {
	m := &targetMarkers{}
	src, vmm, done := targetPair(t, m)
	exchange(t, src, vmm, frame(cmdStart, 0), respOK)
	go func() {
		_, _ = src.Write(frame(cmdState, 1, []byte("s")))
		_, _ = src.Write(frame(cmdComplete, 0))
	}()
	got := make([]byte, 2*headerLen+1)
	if _, err := io.ReadFull(vmm, got); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = vmm.Write(respOK) }() // State's
	if _, err := io.ReadFull(src, make([]byte, headerLen)); err != nil {
		t.Fatal(err)
	}
	if m.received.Load() {
		t.Fatal("State's OK was taken for the completion's")
	}
	go func() { _, _ = vmm.Write(respOK) }() // the completion's
	if _, err := io.ReadFull(src, make([]byte, headerLen)); err != nil || !m.received.Load() {
		t.Fatalf("the completion's OK: %v, received-paused %v", err, m.received.Load())
	}
	_ = vmm.Close()
	if r := targetResult(t, done); !r.ReceivedPaused || r.Err != nil {
		t.Fatalf("result %+v", r)
	}
}
