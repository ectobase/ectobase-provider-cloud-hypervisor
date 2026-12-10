// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
)

func TestEndpoint(t *testing.T) {
	tok, err := NewToken()
	if err != nil || len(tok) != 43 {
		t.Fatalf("NewToken = %q, %v", tok, err)
	}
	e := FormatEndpoint("10.0.0.2:7461", tok)
	if want := "ch-migrate://10.0.0.2:7461/" + tok; e != want {
		t.Fatalf("FormatEndpoint = %q, want %q", e, want)
	}
	hp, got, err := ParseEndpoint(e)
	if err != nil || hp != "10.0.0.2:7461" || got != tok {
		t.Fatalf("ParseEndpoint = %q, %q, %v", hp, got, err)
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

// relay is a listener of host "target" and a client config of host
// "source", from one CA.
func relay(t *testing.T) (*Listener, *tls.Config) {
	t.Helper()
	return relayLog(t, nil)
}

// relayLog is relay with a logger.
func relayLog(t *testing.T, log *slog.Logger) (*Listener, *tls.Config) {
	t.Helper()
	ca := certtest.NewCA(t)
	th, sh := ca.Host(t, "target"), ca.Host(t, "source")
	sconf, err := ServerConfig(th.CA, th.Cert, th.Key)
	if err != nil {
		t.Fatal(err)
	}
	cconf, err := ClientConfig(sh.CA, sh.Cert, sh.Key)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Listen("127.0.0.1:0", sconf, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, cconf
}

// receiver is a unix socket standing in for the target VMM: it echoes.
func receiver(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "relay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "migrate.sock")
	ln, err := net.Listen("unix", path)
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
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return path
}

func TestRelayCarriesTheStreamOnce(t *testing.T) {
	l, cconf := relay(t)
	tok, _ := NewToken()
	l.Register(HashToken(tok), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	endpoint := FormatEndpoint(l.Addr().String(), tok)

	c, err := Dial(t.Context(), endpoint, "m", cconf)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("migration"), 100000)
	go func() { _, _ = c.Write(payload) }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("echo through the relay: %v", err)
	}
	_ = c.Close()

	if _, err := Dial(t.Context(), endpoint, "m", cconf); err == nil || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("second use of a token: %v", err)
	}
}

func TestRelayRefuses(t *testing.T) {
	l, cconf := relay(t)
	expired, _ := NewToken()
	l.Register(HashToken(expired), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(-time.Second)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), expired), "m", cconf); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token: %v", err)
	}
	withdrawn, _ := NewToken()
	l.Register(HashToken(withdrawn), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	l.Unregister(HashToken(withdrawn))
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), withdrawn), "m", cconf); err == nil {
		t.Fatal("a withdrawn token was admitted")
	}

	// A client certificate of another CA fails the TLS handshake.
	other := certtest.NewCA(t).Host(t, "intruder")
	oconf, err := ClientConfig(other.CA, other.Cert, other.Key)
	if err != nil {
		t.Fatal(err)
	}
	oconf.RootCAs = cconf.RootCAs // trusts the target, is not trusted by it
	tok, _ := NewToken()
	l.Register(HashToken(tok), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "m", oconf); err == nil {
		t.Fatal("a client of another CA was admitted")
	}
	// ...and did not burn the token.
	c, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "m", cconf)
	if err != nil {
		t.Fatalf("the token after a refused client: %v", err)
	}
	_ = c.Close()

	// A client without a certificate is refused too.
	tok2, _ := NewToken()
	l.Register(HashToken(tok2), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok2), "m", &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: cconf.RootCAs}); err == nil {
		t.Fatal("a client without a certificate was admitted")
	}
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
	l, cconf := relay(t)
	tok, _ := NewToken()
	h := HashToken(tok)
	if l.Pending(h) {
		t.Fatal("an unregistered token is pending")
	}
	l.Register(h, Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if !l.Pending(h) {
		t.Fatal("a registered token is not pending")
	}
	c, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "m", cconf)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if l.Pending(h) {
		t.Fatal("a claimed token is still pending")
	}
	l.Register(h, Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(-time.Second)})
	if l.Pending(h) {
		t.Fatal("an expired token is pending")
	}
}

// tlsSpy is a TLS listener with h's certificate that asks for no client
// certificate and records every byte a client sends it.
func tlsSpy(t *testing.T, h certtest.Host) (addr string, seen func() []byte) {
	t.Helper()
	cert, err := tls.LoadX509KeyPair(h.Cert, h.Key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		b, _ := io.ReadAll(c)
		done <- b
	}()
	return ln.Addr().String(), func() []byte {
		select {
		case b := <-done:
			return b
		case <-time.After(10 * time.Second):
			t.Fatal("the spy saw no connection")
			return nil
		}
	}
}

func TestDialSendsTheTokenOnlyToTheTarget(t *testing.T) {
	_, cconf := relay(t)
	for name, h := range map[string]certtest.Host{
		"a listener of another CA":             certtest.NewCA(t).Host(t, "target"),
		"a certificate not valid for the host": certtest.NewCA(t).HostFor(t, "target", []string{"elsewhere"}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			conf := cconf.Clone()
			if name == "a certificate not valid for the host" {
				// Trust its CA: only the name check may fail.
				pool := x509.NewCertPool()
				pem, err := os.ReadFile(h.CA)
				if err != nil {
					t.Fatal(err)
				}
				pool.AppendCertsFromPEM(pem)
				conf.RootCAs = pool
			}
			addr, seen := tlsSpy(t, h)
			tok, _ := NewToken()
			_, err := Dial(t.Context(), FormatEndpoint(addr, tok), "m", conf)
			if err == nil {
				t.Fatal("Dial succeeded")
			}
			if strings.Contains(err.Error(), tok) {
				t.Errorf("the error carries the token: %v", err)
			}
			if b := seen(); len(b) != 0 {
				t.Fatalf("the listener received %q", b)
			}
		})
	}
}

func TestRelayRefusesTLS12(t *testing.T) {
	l, cconf := relay(t)
	tok, _ := NewToken()
	l.Register(HashToken(tok), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	old := cconf.Clone()
	old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "m", old); err == nil {
		t.Fatal("a TLS 1.2 client was admitted")
	}
	if !l.Pending(HashToken(tok)) {
		t.Fatal("a refused TLS 1.2 client burned the token")
	}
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
	return !(errors.As(err, &ne) && ne.Timeout())
}

func TestSilentPeersAreClosed(t *testing.T) {
	shortHandshake(t, 300*time.Millisecond)
	l, cconf := relay(t)

	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if !closedWithin(raw, 3*time.Second) {
		t.Error("a peer that never started TLS is still open")
	}

	conf := cconf.Clone()
	conf.ServerName = "127.0.0.1"
	tc, err := tls.Dial("tcp", l.Addr().String(), conf)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tc.Close() }()
	if !closedWithin(tc, 3*time.Second) {
		t.Error("a peer that never sent its handshake line is still open")
	}
}

func TestConcurrentDialsOfOneToken(t *testing.T) {
	l, cconf := relay(t)
	tok, _ := NewToken()
	l.Register(HashToken(tok), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	endpoint := FormatEndpoint(l.Addr().String(), tok)
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := Dial(t.Context(), endpoint, "m", cconf)
			if err != nil {
				return
			}
			mu.Lock()
			ok++
			mu.Unlock()
			_ = c.Close()
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d of %d dials admitted, want 1", ok, n)
	}
}

func TestHandshakesAreBounded(t *testing.T) {
	old := maxHandshakes
	maxHandshakes = 2
	t.Cleanup(func() { maxHandshakes = old })
	l, cconf := relay(t)

	var silent []net.Conn
	for range 2 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		silent = append(silent, c)
	}
	time.Sleep(200 * time.Millisecond) // both accepted
	extra, err := net.Dial("tcp", l.Addr().String())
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
	tok, _ := NewToken()
	l.Register(HashToken(tok), Target{MachineID: "m", Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "m", cconf)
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
	l, cconf := relay(t)
	tok, _ := NewToken()
	l.Register(HashToken(tok), Target{MachineID: "m", Epoch: 3, Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "n", cconf); err == nil || !strings.Contains(err.Error(), "machine") {
		t.Fatalf("Dial for another machine: %v", err)
	}
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), "x"), "", cconf); err == nil {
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

func TestRegisterPrunesExpiredTargets(t *testing.T) {
	l, _ := relay(t)
	l.Register("old", Target{MachineID: "m", Expires: time.Now().Add(-time.Second)})
	l.Register("new", Target{MachineID: "m", Expires: time.Now().Add(time.Minute)})
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.targets["old"]; ok || len(l.targets) != 1 {
		t.Fatalf("targets after Register: %v", l.targets)
	}
}

func TestConnectionAcceptedDuringCloseIsClosed(t *testing.T) {
	l, _ := relay(t)
	_ = l.Close()
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	if l.track(a) {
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
	l, cconf := relayLog(t, slog.New(countHandler{&mu, &n}))
	for range 5 {
		tok, _ := NewToken()
		_, _ = Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), "m", cconf)
	}
	conf := cconf.Clone()
	conf.ServerName = "127.0.0.1"
	c, err := tls.Dial("tcp", l.Addr().String(), conf)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "HELLO\n")
	_, _ = io.Copy(io.Discard, c)
	_ = c.Close()
	mu.Lock()
	defer mu.Unlock()
	if n != 0 {
		t.Fatalf("%d records above Debug for refused handshakes", n)
	}
}
