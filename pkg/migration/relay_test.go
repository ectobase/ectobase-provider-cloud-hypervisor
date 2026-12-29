// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// relayHosts are a source and a target host's directories and relay
// configs, and the target's router.
type relayHosts struct {
	src, dst       string
	scfg, dcfg     RelayConfig
	l              *Listener
	srcRun, dstRun chan error
}

func newRelayHosts(t *testing.T) *relayHosts {
	t.Helper()
	ca := certtest.NewCA(t)
	sh, th := ca.Host(t, "source"), ca.Host(t, "target")
	l, err := Listen("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	tok, _ := NewToken()
	h := &relayHosts{
		src: shortDir(t), dst: shortDir(t), l: l,
		srcRun: make(chan error, 1), dstRun: make(chan error, 1),
	}
	h.scfg = RelayConfig{
		Role: RoleSource, TLS: load(t, sh), MachineID: "m", Epoch: 1,
		Socket: "relay.sock", Endpoint: FormatEndpoint(l.Addr().String(), tok, "g"), AcceptTimeout: 5 * time.Second, Attempt: "attempt-1",
	}
	h.dcfg = RelayConfig{
		Role: RoleTarget, TLS: load(t, th), MachineID: "m", Epoch: 2,
		Socket: "migrate.sock", TokenHash: HashToken(tok), Expires: time.Now().Add(time.Minute),
	}
	if err := BindAttempt(h.dst, "attempt-1"); err != nil {
		t.Fatal(err)
	}
	l.Register(HashToken(tok), Route{Handoff: filepath.Join(h.dst, HandoffSocket), MachineID: "m", Epoch: 2, Expires: h.dcfg.Expires})
	return h
}

// run starts both relays, as their units do, the target first.
func (h *relayHosts) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { h.dstRun <- Run(ctx, h.dst, h.dcfg, nil) }()
	waitFor(t, filepath.Join(h.dst, HandoffSocket))
	go func() { h.srcRun <- Run(ctx, h.src, h.scfg, nil) }()
	waitFor(t, filepath.Join(h.src, h.scfg.Socket))
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never came", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakeTargetVMM receives on dir/migrate.sock and answers every request
// OK, as a receiving cloud-hypervisor does, until the completion, which
// must be CompletePaused.
func fakeTargetVMM(t *testing.T, dir string) <-chan error {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(dir, "migrate.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = c.Close() }()
		hdr := make([]byte, headerLen)
		for {
			if _, err := io.ReadFull(c, hdr); err != nil {
				done <- err
				return
			}
			cmd, n := binary.LittleEndian.Uint16(hdr), binary.LittleEndian.Uint64(hdr[8:])
			if cmd == cmdMemory {
				table := make([]byte, n)
				if _, err := io.ReadFull(c, table); err != nil {
					done <- err
					return
				}
				n = 0
				for i := 0; i < len(table); i += 16 {
					n += binary.LittleEndian.Uint64(table[i+8:])
				}
			}
			if _, err := io.CopyN(io.Discard, c, int64(n)); err != nil {
				done <- err
				return
			}
			if _, err := c.Write(respOK); err != nil {
				done <- err
				return
			}
			if cmd == cmdComplete {
				done <- errors.New("the target VMM received Complete, not CompletePaused")
				return
			}
			if cmd == cmdCompletePaused {
				done <- nil
				return
			}
		}
	}()
	return done
}

// sourceVMM connects to the source relay as cloud-hypervisor's send does.
func sourceVMM(t *testing.T, dir string) net.Conn {
	t.Helper()
	c, err := net.Dial("unix", filepath.Join(dir, "relay.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// send sends req and reads one response.
func send(t *testing.T, c net.Conn, req []byte) []byte {
	t.Helper()
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, headerLen)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, resp); err != nil {
		t.Fatalf("the response: %v", err)
	}
	return resp
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func TestRelaysCarryAMigrationAndRecordIt(t *testing.T) {
	h := newRelayHosts(t)
	received := fakeTargetVMM(t, h.dst)
	h.run(t)
	vmm := sourceVMM(t, h.src)
	for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdConfig, 2, []byte("{}")), memoryFrame([]byte("page")), frame(cmdState, 2, []byte("{}"))} {
		send(t, vmm, req)
	}
	if exists(h.src, ForwardedFile) || !exists(h.dst, ClaimedFile) {
		t.Fatal("the markers before Complete")
	}
	if resp := send(t, vmm, frame(cmdComplete, 0)); binary.LittleEndian.Uint16(resp) != statusOK {
		t.Fatalf("Complete's response %x", resp)
	}
	if !exists(h.src, ForwardedFile) || !exists(h.src, AckedFile) {
		t.Fatal("complete-forwarded and complete-acked are not recorded")
	}
	if a, ok, err := ReadReceivedPaused(h.dst); err != nil || !ok || a != "attempt-1" {
		t.Fatalf("received-paused on the target: %q, %v, %v", a, ok, err)
	}
	waitFor(t, filepath.Join(h.src, DeliveredFile))
	if err := <-received; err != nil {
		t.Fatal(err)
	}
	_ = vmm.Close()
	for name, ch := range map[string]chan error{"source": h.srcRun, "target": h.dstRun} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("the %s relay: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s relay did not end", name)
		}
	}
}

func TestSourceRelayRecordsWhyItFailed(t *testing.T) {
	h := newRelayHosts(t)
	h.l.Unregister(h.dcfg.TokenHash)
	h.run(t)
	vmm := sourceVMM(t, h.src)
	// The source relay dials once the VMM connected, and refuses it.
	_ = vmm.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := vmm.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("the VMM's connection: %v, want its end", err)
	}
	if err := <-h.srcRun; err == nil || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("the source relay: %v", err)
	}
	st, err := ReadStatus(h.src)
	if err != nil || !strings.Contains(st.Message, "unknown token") || st.Stranded {
		t.Fatalf("its status: %+v, %v", st, err)
	}
	if exists(h.src, ForwardedFile) {
		t.Fatal("complete-forwarded without a Complete")
	}
}

// Relays of different versions do not get to talk: the router refuses a source of another version,
// and a source that a router of another version refuses tells its VMM nothing. A VMM that got no
// answer has sent nothing of the guest and not paused it. The token is not spent.
func TestRelaysOfDifferentVersions(t *testing.T) {
	for _, version := range []string{"2", "4", "30"} {
		t.Run("a source of version "+version, func(t *testing.T) {
			h := newRelayHosts(t)
			c, err := net.Dial("tcp", h.l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(c, "ECTOBASE-CH-MIGRATE/"+version+" "+h.dcfg.TokenHash+"\n"); err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(c); err != nil || string(got) != "ERR bad handshake\n" {
				t.Fatalf("the router answers %q, %v", got, err)
			}
			if !h.l.Pending(h.dcfg.TokenHash) || exists(h.dst, ClaimedFile) {
				t.Fatal("the token is spent")
			}
		})
	}
	t.Run("a router of another version", func(t *testing.T) {
		h := newRelayHosts(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		line := make(chan string, 1)
		go func() { // as each version does with a line that is not of its own
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			got, _ := readLine(c)
			line <- got
			_, _ = io.WriteString(c, "ERR bad handshake\n")
		}()
		h.scfg.Endpoint = strings.Replace(h.scfg.Endpoint, h.l.Addr().String(), ln.Addr().String(), 1)
		h.run(t)
		vmm := sourceVMM(t, h.src)
		if _, err := vmm.Write(frame(cmdStart, 0)); err != nil {
			t.Fatal(err)
		}
		_ = vmm.SetReadDeadline(time.Now().Add(10 * time.Second))
		// The end may come as a reset, as nobody read the request.
		if n, err := vmm.Read(make([]byte, 1)); n > 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the VMM reads %d bytes, %v; want the end of the connection", n, err)
		}
		if err := <-h.srcRun; err == nil || !strings.Contains(err.Error(), "bad handshake") {
			t.Fatalf("the source relay: %v", err)
		}
		if got := <-line; !strings.HasPrefix(got, routePrefix) {
			t.Fatalf("the first line is %q, want it to name the version", got)
		}
		if exists(h.src, ForwardedFile) {
			t.Fatal("complete-forwarded without a Complete")
		}
	})
}

func TestSourceRelayGivesUpOnAVMMThatNeverConnects(t *testing.T) {
	h := newRelayHosts(t)
	h.scfg.AcceptTimeout = 200 * time.Millisecond
	h.run(t)
	select {
	case err := <-h.srcRun:
		if err == nil {
			t.Fatal("the source relay ended well without its VMM")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the source relay waits on")
	}
	// The token is not spent.
	if !h.l.Pending(h.dcfg.TokenHash) || exists(h.dst, ClaimedFile) {
		t.Fatal("the token was claimed without a VMM")
	}
}

func TestSourceRelayStrandedAfterComplete(t *testing.T) {
	h := newRelayHosts(t)
	h.scfg.Test.DropAfterComplete = true
	fakeTargetVMM(t, h.dst)
	h.run(t)
	vmm := sourceVMM(t, h.src)
	for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdConfig, 2, []byte("{}")), frame(cmdState, 2, []byte("{}"))} {
		send(t, vmm, req)
	}
	if _, err := vmm.Write(frame(cmdComplete, 0)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := ReadStatus(h.src)
		if err == nil && st.Stranded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source relay's status: %+v, %v", st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !exists(h.src, ForwardedFile) || exists(h.src, AckedFile) {
		t.Fatal("the markers of a lost answer")
	}
	// The relay holds the VMM's connection: the source stays paused.
	if !stillOpen(vmm, time.Second) {
		t.Fatal("the VMM's connection ended")
	}
	select {
	case err := <-h.srcRun:
		t.Fatalf("a stranded source relay ended: %v", err)
	default:
	}
}

func TestRelayConfigRoundTrips(t *testing.T) {
	dir := shortDir(t)
	cfg := RelayConfig{Role: RoleTarget, MachineID: "m", TokenHash: "h", Socket: "migrate.sock", Expires: time.Now().UTC().Round(0),
		TLS: TLS{CA: "ca\n", Cert: "cert\n", Key: "key\n"}}
	if err := WriteRelayConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, RelayConfigFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the config file: %v, %v", fi, err)
	}
	got, err := TakeRelayConfig(filepath.Join(dir, RelayConfigFile))
	if err != nil || got.TokenHash != "h" || got.TLS != cfg.TLS || !got.Expires.Equal(cfg.Expires) {
		t.Fatalf("TakeRelayConfig = %+v, %v", got, err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("the relay has its config, and %v, %v is left", left, err)
	}
	if dropped, err := DropRelayConfig(dir); dropped || err != nil {
		t.Fatalf("DropRelayConfig of a taken one = %t, %v", dropped, err)
	}

	// One that no relay took, and one that the daemon died in.
	if err := WriteRelayConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".tmp-relay.json-1"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if dropped, err := DropRelayConfig(dir); !dropped || err != nil {
		t.Fatalf("DropRelayConfig = %t, %v", dropped, err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("%v, %v is left", left, err)
	}
}

// fakeControl freezes and thaws nothing: Freeze answers after freezeAfter
// (never, while it is negative, until the test ends), or fails with
// freezeErr; it counts the calls.
type fakeControl struct {
	freezeAfter time.Duration
	freezeErr   error
	done        <-chan struct{}

	mu             sync.Mutex
	freezes, thaws []time.Time
}

func (c *fakeControl) Freeze(ctx context.Context) error {
	c.mu.Lock()
	c.freezes = append(c.freezes, time.Now())
	c.mu.Unlock()
	if c.freezeAfter < 0 {
		<-c.done // hangs, whatever its context says
	} else {
		time.Sleep(c.freezeAfter)
	}
	return c.freezeErr
}

func (c *fakeControl) Thaw(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.thaws = append(c.thaws, time.Now())
	return nil
}

func (c *fakeControl) calls() (freezes, thaws int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.freezes), len(c.thaws)
}

// withControl makes the source relay use ctl for its VMM, and freezes time
// out after timeout.
func withControl(t *testing.T, h *relayHosts, ctl *fakeControl, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	ctl.done = done
	oldNew, oldTimeout := newControl, freezeTimeout
	newControl = func(context.Context, launcher.UnitRef) (vmmControl, error) { return ctl, nil }
	freezeTimeout = timeout
	t.Cleanup(func() { newControl, freezeTimeout = oldNew, oldTimeout })
	h.scfg.VMM = &launcher.UnitRef{User: true, Unit: "ectobase-test-vmm.service"}
}

// TestSourceRelayRefusesCompleteWhenTheFreezeFails: a freeze that hangs
// past freezeTimeout, or fails, keeps Complete from the target, thaws the
// VMM and ends both sides. The source runs on; the migration fails.
func TestSourceRelayRefusesCompleteWhenTheFreezeFails(t *testing.T) {
	for name, ctl := range map[string]*fakeControl{
		"hangs": {freezeAfter: -1},
		"fails": {freezeErr: errors.New("the manager refused")},
	} {
		t.Run(name, func(t *testing.T) {
			const timeout = 200 * time.Millisecond
			h := newRelayHosts(t)
			withControl(t, h, ctl, timeout)
			received := fakeTargetVMM(t, h.dst)
			h.run(t)
			vmm := sourceVMM(t, h.src)
			for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdConfig, 2, []byte("{}")), frame(cmdState, 2, []byte("{}"))} {
				send(t, vmm, req)
			}
			start := time.Now()
			if _, err := vmm.Write(frame(cmdComplete, 0)); err != nil {
				t.Fatal(err)
			}
			// Both sides end: the VMM's connection closes, with no answer.
			_ = vmm.SetReadDeadline(time.Now().Add(10 * time.Second))
			if n, err := vmm.Read(make([]byte, headerLen)); !errors.Is(err, io.EOF) {
				t.Fatalf("the VMM's connection after a failed freeze: %d bytes, %v; want its end", n, err)
			}
			select {
			case err := <-h.srcRun:
				if err == nil || !strings.Contains(err.Error(), "freez") {
					t.Fatalf("the source relay: %v, want an error about the freeze", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the source relay did not end")
			}
			if took := time.Since(start); took > timeout+5*time.Second {
				t.Fatalf("the relay gave up after %v, want about %v", took, timeout)
			}
			if err := <-received; err == nil {
				t.Fatal("the target VMM got Complete")
			}
			if exists(h.src, ForwardedFile) {
				t.Fatal("complete-forwarded after a failed freeze")
			}
			if _, thaws := ctl.calls(); thaws == 0 {
				t.Fatal("the VMM was not thawed after the failed freeze")
			}
			if st, err := ReadStatus(h.src); err != nil || st.Stranded {
				t.Fatalf("the source relay's status: %+v, %v; want a failure, not stranded", st, err)
			}
		})
	}
}

// TestALateFreezeIsThawed: a freeze that completes only after freezeTimeout
// gave up on it is thawed again, so the source VMM, whose Complete never
// left, does not stay frozen.
func TestALateFreezeIsThawed(t *testing.T) {
	ctl := &fakeControl{freezeAfter: 400 * time.Millisecond}
	h := newRelayHosts(t)
	withControl(t, h, ctl, 100*time.Millisecond)
	fakeTargetVMM(t, h.dst)
	h.run(t)
	vmm := sourceVMM(t, h.src)
	send(t, vmm, frame(cmdStart, 0))
	if _, err := vmm.Write(frame(cmdComplete, 0)); err != nil {
		t.Fatal(err)
	}
	if err := <-h.srcRun; err == nil {
		t.Fatal("the source relay ended well after its freeze timed out")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctl.mu.Lock()
		late := len(ctl.freezes) == 1 && len(ctl.thaws) > 0 && ctl.thaws[len(ctl.thaws)-1].After(ctl.freezes[0].Add(ctl.freezeAfter))
		ctl.mu.Unlock()
		if late {
			return
		}
		if time.Now().After(deadline) {
			f, th := ctl.calls()
			t.Fatalf("no thaw after the late freeze completed (%d freezes, %d thaws)", f, th)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// answeringConn is a connection whose peer's answer is already there:
// every Read returns it, as on loopback, where the target's OK can arrive
// before the connection is closed.
type answeringConn struct {
	net.Conn
	closed bool
}

func (c *answeringConn) Write(b []byte) (int, error) { return len(b), nil }
func (c *answeringConn) Close() error                { c.closed = true; return nil }
func (c *answeringConn) Read(b []byte) (int, error) {
	return copy(b, frame(statusOK, 0)), nil
}

func TestDropAfterCompleteLosesTheAnswer(t *testing.T) {
	for _, complete := range []uint16{cmdComplete, cmdCompletePaused} {
		inner := &answeringConn{}
		c := newDropAfterComplete(inner)
		buf := make([]byte, headerLen)
		if _, err := c.Read(buf); err != nil {
			t.Fatalf("a Read before Complete: %v", err)
		}
		if _, err := c.Write(frame(complete, 0)); err != nil {
			t.Fatal(err)
		}
		if n, err := c.Read(buf); err == nil {
			t.Fatalf("command %d: a Read after Complete returned %d bytes, no error", complete, n)
		}
		if !inner.closed {
			t.Fatalf("command %d: the connection is open", complete)
		}
	}
}

// Spec #63 across both relays: a Complete the target relay cannot
// validate, after the source relay forwarded it, aborts the receive. The
// target VMM gets no completion and nothing is recorded received; the
// source relay hears no OK and is stranded, holding its VMM (frozen in
// production): the source is not resumed without evidence.
func TestAMalformedCompleteStrandsTheSource(t *testing.T) {
	h := newRelayHosts(t)
	received := fakeTargetVMM(t, h.dst)
	h.run(t)
	vmm := sourceVMM(t, h.src)
	for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdConfig, 2, []byte("{}")), frame(cmdState, 2, []byte("{}"))} {
		send(t, vmm, req)
	}
	bad := frame(cmdComplete, 0)
	bad[5] = 1 // a command header byte
	if _, err := vmm.Write(bad); err != nil {
		t.Fatal(err)
	}
	if err := <-received; err == nil {
		t.Fatal("the target VMM received a completion")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := ReadStatus(h.src)
		if err == nil && st.Stranded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source relay's status: %+v, %v", st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !exists(h.src, ForwardedFile) || exists(h.src, AckedFile) || exists(h.dst, ReceivedPausedFile) {
		t.Fatal("the markers of an aborted receive")
	}
	if !stillOpen(vmm, time.Second) {
		t.Fatal("the source VMM's connection ended")
	}
	select {
	case err := <-h.dstRun:
		if err == nil || !strings.Contains(err.Error(), "command headers") {
			t.Fatalf("the target relay: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the target relay did not end")
	}
}
