// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
)

func TestEndpoint(t *testing.T) {
	tok, err := NewToken()
	if err != nil || len(tok) != 43 {
		t.Fatalf("NewToken = %q, %v", tok, err)
	}
	e := FormatEndpoint("10.0.0.2:7461", tok, "g1")
	if want := "ch-migrate://10.0.0.2:7461/" + tok + "?guest=g1&relay=" + ProtocolVersion; e != want {
		t.Fatalf("FormatEndpoint = %q, want %q", e, want)
	}
	hp, got, err := ParseEndpoint(e)
	if err != nil || hp != "10.0.0.2:7461" || got != tok {
		t.Fatalf("ParseEndpoint = %q, %q, %v", hp, got, err)
	}
	if g, r := EndpointOffers(e); g != "g1" || r != ProtocolVersion {
		t.Fatalf("EndpointOffers = %q, %q", g, r)
	}
	if g, r := EndpointOffers("ch-migrate://10.0.0.2:7461/" + tok); g != "" || r != "" {
		t.Fatalf("EndpointOffers of an endpoint that says nothing = %q, %q", g, r)
	}
	for _, bad := range []string{"", "fake://x", "ch-migrate://h:1/", "ch-migrate:///t", "ch-migrate://h:1/a/b", "conformance://nowhere"} {
		if _, _, err := ParseEndpoint(bad); err == nil {
			t.Errorf("ParseEndpoint(%q) succeeded", bad)
		}
	}
	if HashToken("a") == HashToken("b") || len(HashToken("a")) != 64 {
		t.Fatal("HashToken")
	}
}

// hostRelay is a target host's router, its relay TLS, and a client config
// of the source host, from one CA.
type hostRelay struct {
	ca    *certtest.CA
	l     *Listener
	sconf *tls.Config
	cconf *tls.Config
	log   *slog.Logger
}

// load is what the relay of a migration that starts now uses of h.
func load(t *testing.T, h certtest.Host) TLS {
	t.Helper()
	conf, _, err := Files{CA: h.CA, Cert: h.Cert, Key: h.Key}.Load()
	if err != nil {
		t.Fatal(err)
	}
	return conf
}

func relay(t *testing.T) *hostRelay {
	t.Helper()
	return relayLog(t, nil)
}

// relayLog is relay with a logger for the router and the targets.
func relayLog(t *testing.T, log *slog.Logger) *hostRelay {
	t.Helper()
	ca := certtest.NewCA(t)
	th, sh := ca.Host(t, "target"), ca.Host(t, "source")
	sconf, err := load(t, th).Server()
	if err != nil {
		t.Fatal(err)
	}
	cconf, err := load(t, sh).Client()
	if err != nil {
		t.Fatal(err)
	}
	l, err := Listen("127.0.0.1:0", log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return &hostRelay{ca: ca, l: l, sconf: sconf, cconf: cconf, log: log}
}

// shortDir is a directory short enough for unix sockets.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "relay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testAttempt is the attempt the tests' targets are bound to.
const testAttempt = "attempt-1"

// fakeVMM stands in for a receiving target VMM on a unix socket: it
// answers each request OK (a Memory request's ranges included), and sends
// the commands it received, in order, on cmds once its connection ends.
// answerDelay holds each answer to a completion.
type fakeVMM struct {
	path        string
	cmds        chan []uint16
	answerDelay time.Duration
	// answered carries the error of its answer to the completion.
	answered chan error
}

func newFakeVMM(t *testing.T) *fakeVMM {
	t.Helper()
	v := &fakeVMM{path: filepath.Join(shortDir(t), "migrate.sock"), cmds: make(chan []uint16, 8), answered: make(chan error, 8)}
	ln, err := net.Listen("unix", v.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go v.serve(c)
		}
	}()
	return v
}

func (v *fakeVMM) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	var cmds []uint16
	defer func() { v.cmds <- cmds }()
	hdr := make([]byte, headerLen)
	for {
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		cmd, length := binary.LittleEndian.Uint16(hdr), binary.LittleEndian.Uint64(hdr[8:])
		cmds = append(cmds, cmd)
		n := length
		if cmd == cmdMemory {
			table := make([]byte, length)
			if _, err := io.ReadFull(c, table); err != nil {
				return
			}
			n = 0
			for i := 0; i < len(table); i += 16 {
				n += binary.LittleEndian.Uint64(table[i+8:])
			}
		}
		if _, err := io.CopyN(io.Discard, c, int64(n)); err != nil {
			return
		}
		if cmd == cmdComplete || cmd == cmdCompletePaused {
			time.Sleep(v.answerDelay)
			_, err := c.Write(respOK)
			v.answered <- err
			return
		}
		if _, err := c.Write(respOK); err != nil {
			return
		}
	}
}

// receiver is a fakeVMM's socket.
func receiver(t *testing.T) string { return newFakeVMM(t).path }

// target is a prepared migration target: its relay serving a handoff
// socket, registered with the router, bound to testAttempt.
type target struct {
	token          string
	done           chan error
	claimed        atomic.Bool
	receivedPaused atomic.Bool
	cancel         context.CancelFunc
}

// prepare starts a target relay for machine m whose VMM receives on
// socket, valid until expires.
func (h *hostRelay) prepare(t *testing.T, m, socket string, expires time.Time) *target {
	t.Helper()
	tok, _ := NewToken()
	handoff := filepath.Join(shortDir(t), "handoff.sock")
	ln, err := ListenHandoff(handoff)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tg := &target{token: tok, done: make(chan error, 1), cancel: cancel}
	cfg := TargetConfig{
		TokenHash: HashToken(tok), MachineID: m, Expires: expires, Socket: socket,
		TLS: h.sconf, Log: h.log,
		Claimed: func(attempt string) error {
			if attempt != testAttempt {
				return ErrOtherAttempt
			}
			tg.claimed.Store(true)
			return nil
		},
		ReceivedPaused: func() error { tg.receivedPaused.Store(true); return nil },
	}
	go func() { tg.done <- ServeTarget(ctx, ln, cfg) }()
	t.Cleanup(cancel)
	h.l.Register(HashToken(tok), Route{Handoff: handoff, MachineID: m, Expires: expires})
	return tg
}

func (h *hostRelay) endpoint(tok string) string { return FormatEndpoint(h.l.Addr().String(), tok, "g") }

// roundTrip writes req on c and reads one response header.
func roundTrip(t *testing.T, c net.Conn, req []byte) []byte {
	t.Helper()
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, headerLen)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, resp); err != nil {
		t.Fatalf("the response to command %d: %v", binary.LittleEndian.Uint16(req), err)
	}
	return resp
}

func TestRelayCarriesTheStreamOnce(t *testing.T) {
	h := relay(t)
	vmm := newFakeVMM(t)
	tg := h.prepare(t, "m", vmm.path, time.Now().Add(time.Minute))

	c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatal(err)
	}
	if !tg.claimed.Load() {
		t.Fatal("the claim was not recorded before the OK")
	}
	payload := bytes.Repeat([]byte("migration"), 100000)
	for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdConfig, uint64(len(payload)), payload), memoryFrame(payload), frame(cmdState, 2, []byte("{}"))} {
		if resp := roundTrip(t, c, req); !bytes.Equal(resp, respOK) {
			t.Fatalf("response %x", resp)
		}
	}
	if tg.receivedPaused.Load() {
		t.Fatal("received-paused before the completion")
	}
	if resp := roundTrip(t, c, frame(cmdComplete, 0)); !bytes.Equal(resp, respOK) || !tg.receivedPaused.Load() {
		t.Fatalf("the completion's response %x, received-paused %v", resp, tg.receivedPaused.Load())
	}
	_ = c.Close()
	if got := <-vmm.cmds; !slices.Equal(got, []uint16{cmdStart, cmdConfig, cmdMemory, cmdState, cmdCompletePaused}) {
		t.Fatalf("the VMM received %v: Complete must arrive as CompletePaused", got)
	}
	select {
	case err := <-tg.done:
		if err != nil {
			t.Fatalf("ServeTarget after its stream: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeTarget did not end with its stream")
	}

	if _, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf); err == nil || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("second use of a token: %v", err)
	}
}

// A source of another attempt is refused, and the token stays for the
// attempt the receive is bound to.
func TestRelayRefusesAnotherAttempt(t *testing.T) {
	h := relay(t)
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	if _, err := Dial(t.Context(), h.endpoint(tg.token), "m", "attempt-2", h.cconf); err == nil || !strings.Contains(err.Error(), ErrOtherAttempt.Error()) {
		t.Fatalf("a source of another attempt: %v", err)
	}
	if tg.claimed.Load() {
		t.Fatal("a source of another attempt claimed the receive")
	}
	c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatalf("the bound attempt after another: %v", err)
	}
	_ = c.Close()
}

// The stream runs in the target relay, not in the router: closing the
// router (a provider's restart) leaves it alone.
func TestTheStreamOutlivesTheRouter(t *testing.T) {
	h := relay(t)
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := h.l.Close(); err != nil {
		t.Fatal(err)
	}
	for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdConfig, 1, []byte("a")), frame(cmdConfig, 1, []byte("b"))} {
		if resp := roundTrip(t, c, req); !bytes.Equal(resp, respOK) {
			t.Fatalf("the stream after the router closed: %x", resp)
		}
	}
}

// After the source's side ends, the target VMM may still answer (its OK
// to the completion): the relay takes the answer instead of failing the
// VMM's write, which would make cloud-hypervisor shut the received VM
// down, and records the guest received.
func TestTargetTakesTheVMMsAnswerAfterTheSourceEnded(t *testing.T) {
	h := relay(t)
	vmm := newFakeVMM(t)
	vmm.answerDelay = 300 * time.Millisecond // the source is gone by then
	tg := h.prepare(t, "m", vmm.path, time.Now().Add(time.Minute))
	c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range [][]byte{frame(cmdStart, 0), frame(cmdState, 1, []byte("s"))} {
		roundTrip(t, c, req)
	}
	if _, err := c.Write(frame(cmdComplete, 0)); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	select {
	case err := <-vmm.answered:
		if err != nil {
			t.Fatalf("the VMM's answer after the source ended: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the VMM never answered")
	}
	if err := <-tg.done; err != nil || !tg.receivedPaused.Load() {
		t.Fatalf("ServeTarget: %v, received-paused %v", err, tg.receivedPaused.Load())
	}
}

func TestRelayRefuses(t *testing.T) {
	h := relay(t)
	expired := h.prepare(t, "m", receiver(t), time.Now().Add(-time.Second))
	if _, err := Dial(t.Context(), h.endpoint(expired.token), "m", testAttempt, h.cconf); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token: %v", err)
	}
	withdrawn := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	h.l.Unregister(HashToken(withdrawn.token))
	if _, err := Dial(t.Context(), h.endpoint(withdrawn.token), "m", testAttempt, h.cconf); err == nil {
		t.Fatal("a withdrawn token was admitted")
	}

	// A client certificate of another CA fails the TLS handshake.
	other := certtest.NewCA(t).Host(t, "intruder")
	oconf, err := load(t, other).Client()
	if err != nil {
		t.Fatal(err)
	}
	oconf.RootCAs = h.cconf.RootCAs // trusts the target, is not trusted by it
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	if _, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, oconf); err == nil {
		t.Fatal("a client of another CA was admitted")
	}
	// ...and did not burn the token.
	c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatalf("the token after a refused client: %v", err)
	}
	_ = c.Close()

	// So does a certificate of the CA that is no host's for migrations. (With TLS 1.3
	// the client learns it when it reads.)
	own := h.ca.HostFor(t, "system:computelet:a", []string{"ectobase:computelets"}, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	cert, err := tls.LoadX509KeyPair(own.Cert, own.Key)
	if err != nil {
		t.Fatal(err)
	}
	wrong := h.cconf.Clone()
	wrong.Certificates = []tls.Certificate{cert}
	tg1 := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	if _, err := Dial(t.Context(), h.endpoint(tg1.token), "m", testAttempt, wrong); err == nil {
		t.Fatal("a certificate of another group was admitted")
	}
	if c, err = Dial(t.Context(), h.endpoint(tg1.token), "m", testAttempt, h.cconf); err != nil {
		t.Fatalf("the token after a client of another group: %v", err)
	}
	_ = c.Close()

	// A client without a certificate is refused too.
	tg2 := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	if _, err := Dial(t.Context(), h.endpoint(tg2.token), "m", testAttempt, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: h.cconf.RootCAs}); err == nil {
		t.Fatal("a client without a certificate was admitted")
	}

	// A token whose hash routes to the target but which is wrong: refused,
	// and the right one still works.
	tg3 := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	forged, _ := NewToken()
	if _, err := dialRouted(t.Context(), h.l.Addr().String(), HashToken(tg3.token), forged, "m", testAttempt, h.cconf); err == nil || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("a forged token: %v", err)
	}
	c, err = Dial(t.Context(), h.endpoint(tg3.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatalf("the token after a forged one: %v", err)
	}
	_ = c.Close()
}

func TestSpliceEndsBothSides(t *testing.T) {
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	done := make(chan struct{})
	go func() { Splice(a2, b1); close(done) }()
	_ = a1.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Splice did not end when one side closed")
	}
	if _, err := b2.Read(make([]byte, 1)); err == nil {
		t.Fatal("the other side is still open")
	}
}

func TestPending(t *testing.T) {
	h := relay(t)
	tok, _ := NewToken()
	hash := HashToken(tok)
	if h.l.Pending(hash) {
		t.Fatal("an unregistered token is pending")
	}
	h.l.Register(hash, Route{MachineID: "m", Handoff: "/nowhere", Expires: time.Now().Add(time.Minute)})
	if !h.l.Pending(hash) {
		t.Fatal("a registered token is not pending")
	}
	h.l.Unregister(hash)
	if h.l.Pending(hash) {
		t.Fatal("a withdrawn token is pending")
	}
	h.l.Register(hash, Route{MachineID: "m", Handoff: "/nowhere", Expires: time.Now().Add(-time.Second)})
	if h.l.Pending(hash) {
		t.Fatal("an expired token is pending")
	}
}

// spy is a host that routes any token and then serves TLS with h's
// certificate, asking for no client certificate; it records every byte a
// client sends inside TLS, and the route line.
func spy(t *testing.T, h certtest.Host) (addr string, seen func() (route, inside []byte)) {
	t.Helper()
	cert, err := tls.LoadX509KeyPair(h.Cert, h.Key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	type got struct{ route, inside []byte }
	done := make(chan got, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		line, _ := readLine(c)
		_, _ = io.WriteString(c, "OK\n")
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
		b, _ := io.ReadAll(tc)
		done <- got{[]byte(line), b}
	}()
	return ln.Addr().String(), func() ([]byte, []byte) {
		select {
		case g := <-done:
			return g.route, g.inside
		case <-time.After(10 * time.Second):
			t.Fatal("the spy saw no connection")
			return nil, nil
		}
	}
}

func TestDialSendsTheTokenOnlyToTheTarget(t *testing.T) {
	h := relay(t)
	const otherCA = "a listener of another CA"
	for name, host := range map[string]certtest.Host{
		otherCA:                                certtest.NewCA(t).Host(t, "target"),
		"a certificate not valid for the host": certtest.NewCA(t).HostFor(t, "target", []string{Group}, []string{"elsewhere"}, nil),
		"a certificate of another group": certtest.NewCA(t).HostFor(t, "target", []string{"ectobase:computelets"}, []string{"localhost"},
			[]net.IP{net.ParseIP("127.0.0.1")}),
	} {
		t.Run(name, func(t *testing.T) {
			conf := h.cconf.Clone()
			if name != otherCA {
				// Trust its CA: only the check of the name, or of the group, may fail.
				pool := x509.NewCertPool()
				pem, err := os.ReadFile(host.CA)
				if err != nil {
					t.Fatal(err)
				}
				pool.AppendCertsFromPEM(pem)
				conf.RootCAs = pool
			}
			addr, seen := spy(t, host)
			tok, _ := NewToken()
			_, err := Dial(t.Context(), FormatEndpoint(addr, tok, "g"), "m", testAttempt, conf)
			if err == nil {
				t.Fatal("Dial succeeded")
			}
			if strings.Contains(err.Error(), tok) {
				t.Errorf("the error carries the token: %v", err)
			}
			route, inside := seen()
			if bytes.Contains(route, []byte(tok)) || len(inside) != 0 {
				t.Fatalf("the listener received %q, then %q inside TLS", route, inside)
			}
		})
	}
}

func TestRelayRefusesTLS12(t *testing.T) {
	h := relay(t)
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	old := h.cconf.Clone()
	old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if _, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, old); err == nil {
		t.Fatal("a TLS 1.2 client was admitted")
	}
	c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
	if err != nil {
		t.Fatalf("a refused TLS 1.2 client burned the token: %v", err)
	}
	_ = c.Close()
}

// shortHandshake shortens handshakeTimeout for one test.
func shortHandshake(t *testing.T, d time.Duration) {
	old := handshakeTimeout
	handshakeTimeout = d
	t.Cleanup(func() { handshakeTimeout = old })
}

// closedWithin reports whether the peer closes c within d.
func closedWithin(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	return !errors.As(err, &ne) || !ne.Timeout()
}

func TestSilentPeersAreClosed(t *testing.T) {
	shortHandshake(t, 300*time.Millisecond)
	h := relay(t)

	raw, err := net.Dial("tcp", h.l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if !closedWithin(raw, 3*time.Second) {
		t.Error("a peer that never sent its route is still open")
	}

	// Routed, then silent: the target relay closes it.
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	routed, err := net.Dial("tcp", h.l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = routed.Close() }()
	if _, err := io.WriteString(routed, routeLine(HashToken(tg.token))); err != nil {
		t.Fatal(err)
	}
	if line, err := readLine(routed); err != nil || line != "OK" {
		t.Fatalf("the route: %q, %v", line, err)
	}
	if !closedWithin(routed, 3*time.Second) {
		t.Error("a routed peer that never started TLS is still open")
	}

	// TLS, then silent.
	routed2, err := net.Dial("tcp", h.l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = routed2.Close() }()
	_, _ = io.WriteString(routed2, routeLine(HashToken(tg.token)))
	if line, err := readLine(routed2); err != nil || line != "OK" {
		t.Fatalf("the route: %q, %v", line, err)
	}
	conf := h.cconf.Clone()
	conf.ServerName = "127.0.0.1"
	tc := tls.Client(routed2, conf)
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(tc, 3*time.Second) {
		t.Error("a peer that never sent its token is still open")
	}
}

func TestConcurrentDialsOfOneToken(t *testing.T) {
	h := relay(t)
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	const n = 8
	var wg sync.WaitGroup
	var ok atomic.Int32
	for range n {
		wg.Go(func() {
			c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
			if err != nil {
				return
			}
			ok.Add(1)
			_ = c.Close()
		})
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d of %d dials admitted, want 1", ok.Load(), n)
	}
}

func TestHandshakesAreBounded(t *testing.T) {
	old := maxHandshakes
	maxHandshakes = 2
	t.Cleanup(func() { maxHandshakes = old })
	h := relay(t)

	var silent []net.Conn
	for range 2 {
		c, err := net.Dial("tcp", h.l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		silent = append(silent, c)
	}
	time.Sleep(200 * time.Millisecond) // both accepted
	extra, err := net.Dial("tcp", h.l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = extra.Close() }()
	if !closedWithin(extra, 2*time.Second) {
		t.Fatal("a handshake beyond the bound was not closed at once")
	}

	for _, c := range silent {
		_ = c.Close()
	}
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no handshake slot came back: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestMachineMismatchIsRefused(t *testing.T) {
	h := relay(t)
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	if _, err := Dial(t.Context(), h.endpoint(tg.token), "n", testAttempt, h.cconf); err == nil || !strings.Contains(err.Error(), "machine") {
		t.Fatalf("Dial for another machine: %v", err)
	}
	// The token is burned: the target relay ends.
	select {
	case err := <-tg.done:
		if err == nil {
			t.Fatal("ServeTarget ended without an error after a burned token")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeTarget goes on after a burned token")
	}
	if _, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, h.cconf); err == nil {
		t.Fatal("a burned token was admitted")
	}
	if _, err := Dial(t.Context(), h.endpoint("x"), "", testAttempt, h.cconf); err == nil {
		t.Fatal("Dial without a machine succeeded")
	}
}

func TestParseEndpointKeepsTheTokenOutOfErrors(t *testing.T) {
	for _, bad := range []string{"ch-migrate://h:1/SECRET%zz", "ch-migrate://h:1/SECRET\x7f", "ch-migrate://h:1/SECRET/x", "x://h:1/SECRET"} {
		_, _, err := ParseEndpoint(bad)
		if err == nil {
			t.Fatalf("ParseEndpoint(%q) succeeded", bad)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("ParseEndpoint(%q): %v", bad, err)
		}
	}
}

func TestRegisterPrunesExpiredRoutes(t *testing.T) {
	h := relay(t)
	h.l.Register("old", Route{MachineID: "m", Expires: time.Now().Add(-time.Second)})
	h.l.Register("new", Route{MachineID: "m", Expires: time.Now().Add(time.Minute)})
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	if _, ok := h.l.routes["old"]; ok || len(h.l.routes) != 1 {
		t.Fatalf("routes after Register: %v", h.l.routes)
	}
}

func TestConnectionAcceptedDuringCloseIsClosed(t *testing.T) {
	h := relay(t)
	_ = h.l.Close()
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	if h.l.track(a) {
		t.Fatal("a closed listener took a connection")
	}
	_ = b.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := b.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection is open: %v", err)
	}
}

// countHandler counts the records at Info and above.
type countHandler struct {
	mu *sync.Mutex
	n  *int
}

func (h countHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }
func (h countHandler) Handle(context.Context, slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.n++
	return nil
}
func (h countHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h countHandler) WithGroup(string) slog.Handler      { return h }

func TestRefusedHandshakesLogAtDebug(t *testing.T) {
	var mu sync.Mutex
	n := 0
	h := relayLog(t, slog.New(countHandler{&mu, &n}))
	for range 5 {
		tok, _ := NewToken()
		_, _ = Dial(t.Context(), h.endpoint(tok), "m", testAttempt, h.cconf)
	}
	raw, err := net.Dial("tcp", h.l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(raw, "HELLO\n")
	_, _ = io.Copy(io.Discard, raw)
	_ = raw.Close()
	// Refusals inside the target relay too: a forged token.
	tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
	forged, _ := NewToken()
	_, _ = dialRouted(t.Context(), h.l.Addr().String(), HashToken(tg.token), forged, "m", testAttempt, h.cconf)
	mu.Lock()
	defer mu.Unlock()
	if n != 0 {
		t.Fatalf("%d records above Debug for refused handshakes", n)
	}
}
