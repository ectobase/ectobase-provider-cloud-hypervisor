// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package migration is the live-migration relay between two providers.
// cloud-hypervisor's migration stream runs over unix sockets on each host;
// the relay carries it between the hosts over mutually authenticated TLS
// 1.3, and admits a stream only with a one-time token the target minted
// for one machine:
//
//	source CH --unix:relay.sock--> source provider ==TLS==> target relay
//	listener --unix:migrate.sock--> target CH
//
// The endpoint PrepareMigration returns is ch-migrate://<host:port>/<token>.
// The source sends "ECTOBASE-CH-MIGRATE/1 <token> <machine id>\n"; the
// listener answers "OK\n" and splices, or "ERR <reason>\n" and closes. A
// token is for one machine: presented with another machine id it is
// refused, and burned.
package migration

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Scheme is the endpoints' URL scheme.
const Scheme = "ch-migrate"

// handshake is the first line a source sends.
const handshake = "ECTOBASE-CH-MIGRATE/1 "

// handshakeTimeout bounds the TLS and token handshake. A variable for the
// tests.
var handshakeTimeout = 10 * time.Second

// maxHandshakes bounds the handshakes in progress. A variable for the tests.
var maxHandshakes = 64

// NewToken returns a fresh one-time token: 32 random bytes, base64url.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken is the key a token is registered under.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// FormatEndpoint is the endpoint of token at the listener hostport.
func FormatEndpoint(hostport, token string) string {
	return (&url.URL{Scheme: Scheme, Host: hostport, Path: "/" + token}).String()
}

// ParseEndpoint splits an endpoint into its listener and its token.
func ParseEndpoint(endpoint string) (hostport, token string, err error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		// url.Parse quotes the endpoint, token and all.
		return "", "", errors.New("migration endpoint: malformed endpoint")
	}
	token = strings.TrimPrefix(u.Path, "/")
	if u.Scheme != Scheme || u.Host == "" || token == "" || strings.Contains(token, "/") {
		return "", "", fmt.Errorf("migration endpoint: want %s://host:port/token", Scheme)
	}
	return u.Host, token, nil
}

// loadPool reads a PEM CA bundle.
func loadPool(caFile string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s: no certificate", caFile)
	}
	return pool, nil
}

// ServerConfig is the listener's TLS: TLS 1.3, the host's certificate, and
// a client certificate of the CA required.
func ServerConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	pool, err := loadPool(caFile)
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}, nil
}

// ClientConfig is the source's TLS: TLS 1.3, the host's certificate, and
// the target's certificate verified against the CA and the endpoint's host.
func ClientConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	pool, err := loadPool(caFile)
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, RootCAs: pool}, nil
}

// Target is where a registered token's stream goes.
type Target struct {
	// Socket is the target VMM's receive socket (unix).
	Socket  string
	Expires time.Time
	// MachineID is the machine the stream migrates: the source names it in
	// its handshake, and another is refused.
	MachineID string
	// Epoch is the target's epoch of the machine, for the log.
	Epoch int64
}

// Listener is the target host's relay listener.
type Listener struct {
	ln  net.Listener
	log *slog.Logger
	// slots bounds the handshakes in progress (maxHandshakes).
	slots chan struct{}

	mu      sync.Mutex
	closed  bool
	targets map[string]Target // by HashToken
	conns   map[net.Conn]struct{}
	wg      sync.WaitGroup
}

// Listen listens on addr (host:port) with conf (ServerConfig).
func Listen(addr string, conf *tls.Config, log *slog.Logger) (*Listener, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ln, err := tls.Listen("tcp", addr, conf)
	if err != nil {
		return nil, err
	}
	l := &Listener{
		ln:      ln,
		log:     log,
		slots:   make(chan struct{}, maxHandshakes),
		targets: map[string]Target{},
		conns:   map[net.Conn]struct{}{},
	}
	l.wg.Add(1)
	go l.serve()
	return l, nil
}

// Addr is the address the listener listens on.
func (l *Listener) Addr() net.Addr { return l.ln.Addr() }

// Register admits one stream with the token whose hash is tokenHash to t,
// until t.Expires. It forgets the targets that expired.
func (l *Listener) Register(tokenHash string, t Target) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for h, o := range l.targets {
		if now.After(o.Expires) {
			delete(l.targets, h)
		}
	}
	l.targets[tokenHash] = t
}

// Pending reports whether the token whose hash is tokenHash is registered,
// unclaimed and unexpired.
func (l *Listener) Pending(tokenHash string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.targets[tokenHash]
	return ok && time.Now().Before(t.Expires)
}

// Unregister withdraws a token.
func (l *Listener) Unregister(tokenHash string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.targets, tokenHash)
}

// Close stops listening and ends the streams.
func (l *Listener) Close() error {
	err := l.ln.Close()
	l.mu.Lock()
	l.closed = true
	for c := range l.conns {
		_ = c.Close()
	}
	l.mu.Unlock()
	l.wg.Wait()
	return err
}

func (l *Listener) serve() {
	defer l.wg.Done()
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return
		}
		select {
		case l.slots <- struct{}{}:
		default:
			// Too many handshakes in progress.
			l.log.Debug("migration relay: too many handshakes", "peer", c.RemoteAddr())
			_ = c.Close()
			continue
		}
		if !l.track(c) {
			<-l.slots
			return
		}
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			defer func() {
				_ = c.Close()
				l.mu.Lock()
				delete(l.conns, c)
				l.mu.Unlock()
			}()
			l.handle(c)
		}()
	}
}

// track adds c to the open connections; false, and c closed, when the
// listener is closed.
func (l *Listener) track(c net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		_ = c.Close()
		return false
	}
	l.conns[c] = struct{}{}
	return true
}

// claim takes the token's target for machineID: once, and only before it
// expires. A token presented for another machine is burned too.
func (l *Listener) claim(token, machineID string) (Target, error) {
	h := HashToken(token)
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.targets[h]
	if !ok {
		return Target{}, errors.New("unknown token")
	}
	delete(l.targets, h)
	if time.Now().After(t.Expires) {
		return Target{}, errors.New("expired token")
	}
	if t.MachineID != machineID {
		return Target{}, errors.New("the token is for another machine")
	}
	return t, nil
}

// handle serves one connection. It holds a handshake slot until the
// handshake is over. Refused handshakes log at Debug: anyone who reaches
// the port can make them.
func (l *Listener) handle(c net.Conn) {
	slot := true
	release := func() {
		if slot {
			slot = false
			<-l.slots
		}
	}
	defer release()
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	r := bufio.NewReader(io.LimitReader(c, 256))
	line, err := r.ReadString('\n')
	token, machineID, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(line, handshake), "\n"), " ")
	if err != nil || !strings.HasPrefix(line, handshake) || !ok || token == "" || machineID == "" {
		l.log.Debug("migration relay: bad handshake", "peer", c.RemoteAddr())
		_, _ = io.WriteString(c, "ERR bad handshake\n")
		return
	}
	t, err := l.claim(token, machineID)
	if err != nil {
		l.log.Debug("migration relay: refused", "peer", c.RemoteAddr(), "machine", machineID, "error", err)
		_, _ = io.WriteString(c, "ERR "+err.Error()+"\n")
		return
	}
	l.log.Info("migration relay: claimed", "peer", c.RemoteAddr(), "machine", t.MachineID, "epoch", t.Epoch)
	vmm, err := net.Dial("unix", t.Socket)
	if err != nil {
		l.log.Error("migration relay: the target VMM", "machine", t.MachineID, "error", err)
		_, _ = io.WriteString(c, "ERR the target is not receiving\n")
		return
	}
	defer func() { _ = vmm.Close() }()
	if _, err := io.WriteString(c, "OK\n"); err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	release()
	Splice(c, vmm)
}

// Dial connects to endpoint's listener with conf (ClientConfig) and
// presents its token for machineID. The connection then carries the
// stream. The token goes only to a listener whose certificate the CA
// issued for the endpoint's host.
func Dial(ctx context.Context, endpoint, machineID string, conf *tls.Config) (net.Conn, error) {
	hostport, token, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if machineID == "" || strings.ContainsAny(machineID, " \n") {
		return nil, fmt.Errorf("migration relay: invalid machine id %q", machineID)
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, fmt.Errorf("migration endpoint: %w", err)
	}
	conf = conf.Clone()
	conf.ServerName = host
	d := tls.Dialer{Config: conf, NetDialer: &net.Dialer{Timeout: handshakeTimeout}}
	c, err := d.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return nil, fmt.Errorf("migration relay %s: %w", hostport, err)
	}
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	if _, err := io.WriteString(c, handshake+token+" "+machineID+"\n"); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("migration relay %s: %w", hostport, err)
	}
	// One byte at a time: nothing of the stream may be buffered here.
	var answer []byte
	b := make([]byte, 1)
	for len(answer) < 256 {
		if _, err := io.ReadFull(c, b); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("migration relay %s: %w", hostport, err)
		}
		if b[0] == '\n' {
			break
		}
		answer = append(answer, b[0])
	}
	if string(answer) != "OK" {
		_ = c.Close()
		return nil, fmt.Errorf("migration relay %s refused: %s", hostport, strings.TrimPrefix(string(answer), "ERR "))
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}

// Splice copies a to b and b to a until either side ends, then closes
// both.
func Splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}
