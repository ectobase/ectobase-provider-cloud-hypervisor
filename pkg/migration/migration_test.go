// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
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
	l, err := Listen("127.0.0.1:0", sconf, nil)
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
	l.Register(HashToken(tok), Target{Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	endpoint := FormatEndpoint(l.Addr().String(), tok)

	c, err := Dial(t.Context(), endpoint, cconf)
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

	if _, err := Dial(t.Context(), endpoint, cconf); err == nil || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("second use of a token: %v", err)
	}
}

func TestRelayRefuses(t *testing.T) {
	l, cconf := relay(t)
	expired, _ := NewToken()
	l.Register(HashToken(expired), Target{Socket: receiver(t), Expires: time.Now().Add(-time.Second)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), expired), cconf); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token: %v", err)
	}
	withdrawn, _ := NewToken()
	l.Register(HashToken(withdrawn), Target{Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	l.Unregister(HashToken(withdrawn))
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), withdrawn), cconf); err == nil {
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
	l.Register(HashToken(tok), Target{Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), oconf); err == nil {
		t.Fatal("a client of another CA was admitted")
	}
	// ...and did not burn the token.
	c, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), cconf)
	if err != nil {
		t.Fatalf("the token after a refused client: %v", err)
	}
	_ = c.Close()

	// A client without a certificate is refused too.
	tok2, _ := NewToken()
	l.Register(HashToken(tok2), Target{Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if _, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok2), &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: cconf.RootCAs}); err == nil {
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
	l.Register(h, Target{Socket: receiver(t), Expires: time.Now().Add(time.Minute)})
	if !l.Pending(h) {
		t.Fatal("a registered token is not pending")
	}
	c, err := Dial(t.Context(), FormatEndpoint(l.Addr().String(), tok), cconf)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if l.Pending(h) {
		t.Fatal("a claimed token is still pending")
	}
	l.Register(h, Target{Socket: receiver(t), Expires: time.Now().Add(-time.Second)})
	if l.Pending(h) {
		t.Fatal("an expired token is pending")
	}
}
