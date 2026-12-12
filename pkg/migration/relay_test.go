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
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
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
		Role: RoleSource, CA: sh.CA, Cert: sh.Cert, Key: sh.Key, MachineID: "m", Epoch: 1,
		Socket: "relay.sock", Endpoint: FormatEndpoint(l.Addr().String(), tok), AcceptTimeout: 5 * time.Second,
	}
	h.dcfg = RelayConfig{
		Role: RoleTarget, CA: th.CA, Cert: th.Cert, Key: th.Key, MachineID: "m", Epoch: 2,
		Socket: "migrate.sock", TokenHash: HashToken(tok), Expires: time.Now().Add(time.Minute),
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
// OK, as a receiving cloud-hypervisor does, until Complete.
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
	cfg := RelayConfig{Role: RoleTarget, MachineID: "m", TokenHash: "h", Socket: "migrate.sock", Expires: time.Now().UTC().Round(0)}
	if err := WriteRelayConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, RelayConfigFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the config file: %v, %v", fi, err)
	}
	got, err := ReadRelayConfig(filepath.Join(dir, RelayConfigFile))
	if err != nil || got.TokenHash != "h" || !got.Expires.Equal(cfg.Expires) {
		t.Fatalf("ReadRelayConfig = %+v, %v", got, err)
	}
}
