// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package migration is the live-migration relay between two providers.
// cloud-hypervisor's migration stream runs over unix sockets on each host;
// the relay carries it between the hosts over mutually authenticated TLS
// 1.3, and admits a stream only with a one-time token the target minted
// for one machine. Each migration's halves run in relay processes of their
// own (ectobase-ch-relay, Main), in units apart from the provider, so a
// provider's restart never cuts a stream:
//
//	source CH --unix:relay.sock--> source relay ==TLS==> target relay
//	--unix:migrate.sock--> target CH
//
// The target host's provider runs the router (Listener) on the host's one
// migration port. The endpoint PrepareMigration returns is
// ch-migrate://<host:port>/<token>. The source relay connects and sends,
// in the clear, "ECTOBASE-CH-MIGRATE/2 <sha256 of the token, hex>\n"; the
// router hands the connection, by descriptor, to the target relay that
// hash names (or answers "ERR <reason>\n" and closes). The target relay
// answers "OK\n", serves TLS, and reads "TOKEN <token> <machine id>\n"
// inside it; it answers "OK\n" and splices, or "ERR <reason>\n" and
// closes. A token is for one machine: presented with another machine id it
// is refused, and burned.
//
// The source relay reads cloud-hypervisor's framing (RelaySource) and
// records the switchover in the VM's directory: complete-forwarded before
// it forwards Complete, complete-acked after the target's OK. After
// Complete it never closes the source VMM's connection on its own.
package migration

import (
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
	"syscall"
	"time"
)

// Scheme is the endpoints' URL scheme.
const Scheme = "ch-migrate"

// ProtocolVersion is the relays' protocol: the route line, the token
// handshake (token, machine and attempt), the paused completion and the
// markers. Two hosts whose relays speak different versions cannot migrate
// between them, so it is part of the migration group.
const ProtocolVersion = "3"

// routePrefix starts the line that routes a connection; handshake starts
// the token line inside TLS.
const (
	routePrefix = "ECTOBASE-CH-MIGRATE/" + ProtocolVersion + " "
	handshake   = "TOKEN "
)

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

// Route is where the router hands a registered token's connections: the
// handoff socket of the machine's target relay.
type Route struct {
	// Handoff is the target relay's handoff socket (unix).
	Handoff string
	Expires time.Time
	// MachineID and Epoch are the target's, for the log; the target relay
	// checks the machine.
	MachineID string
	Epoch     int64
}

// Listener is the target host's router: it reads each connection's
// plaintext route line and hands the connection, by descriptor, to the
// target relay its token hash names. It never holds a stream: the target
// relay, a process of its own, does the TLS, the token check and the
// stream, so a provider's restart (Close) cuts none.
type Listener struct {
	ln  net.Listener
	log *slog.Logger
	// slots bounds the route handshakes in progress (maxHandshakes).
	slots chan struct{}

	mu     sync.Mutex
	closed bool
	routes map[string]Route // by HashToken
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

// Listen listens on addr (host:port).
func Listen(addr string, log *slog.Logger) (*Listener, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	l := &Listener{
		ln:     ln,
		log:    log,
		slots:  make(chan struct{}, maxHandshakes),
		routes: map[string]Route{},
		conns:  map[net.Conn]struct{}{},
	}
	l.wg.Add(1)
	go l.serve()
	return l, nil
}

// Addr is the address the listener listens on.
func (l *Listener) Addr() net.Addr { return l.ln.Addr() }

// Register routes the token whose hash is tokenHash to r, until
// r.Expires. It forgets the routes that expired.
func (l *Listener) Register(tokenHash string, r Route) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for h, o := range l.routes {
		if now.After(o.Expires) {
			delete(l.routes, h)
		}
	}
	l.routes[tokenHash] = r
}

// Pending reports whether the token whose hash is tokenHash is routed and
// unexpired.
func (l *Listener) Pending(tokenHash string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.routes[tokenHash]
	return ok && time.Now().Before(r.Expires)
}

// Unregister withdraws a token.
func (l *Listener) Unregister(tokenHash string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.routes, tokenHash)
}

// Close stops listening and ends the route handshakes in progress. The
// streams, in the target relays, go on.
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
			l.log.Debug("migration router: too many handshakes", "peer", c.RemoteAddr())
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
			defer func() { <-l.slots }()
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

// route is the route of tokenHash, or why there is none.
func (l *Listener) route(tokenHash string) (Route, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.routes[tokenHash]
	switch {
	case !ok:
		return Route{}, errors.New("unknown token")
	case time.Now().After(r.Expires):
		return Route{}, errors.New("expired token")
	}
	return r, nil
}

// handle routes one connection. Refused handshakes log at Debug: anyone
// who reaches the port can make them.
func (l *Listener) handle(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	line, err := readLine(c)
	hash, ok := strings.CutPrefix(line, routePrefix)
	if err != nil || !ok || len(hash) != 64 {
		l.log.Debug("migration router: bad handshake", "peer", c.RemoteAddr())
		_, _ = io.WriteString(c, "ERR bad handshake\n")
		return
	}
	r, err := l.route(hash)
	if err != nil {
		l.log.Debug("migration router: refused", "peer", c.RemoteAddr(), "error", err)
		_, _ = io.WriteString(c, "ERR "+err.Error()+"\n")
		return
	}
	if err := handOff(r.Handoff, c); err != nil {
		// The target relay claimed its token, or is gone.
		l.log.Debug("migration router: the target relay", "machine", r.MachineID, "epoch", r.Epoch, "error", err)
		_, _ = io.WriteString(c, "ERR unknown token\n")
		return
	}
	l.log.Debug("migration router: handed over", "peer", c.RemoteAddr(), "machine", r.MachineID, "epoch", r.Epoch)
}

// handOff passes c's descriptor to the target relay on the unix socket
// path. The relay answers the source from then on.
func handOff(path string, c net.Conn) error {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return fmt.Errorf("a %T cannot be handed over", c)
	}
	f, err := tc.File()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	d := net.Dialer{Timeout: handshakeTimeout}
	hc, err := d.Dial("unix", path)
	if err != nil {
		return err
	}
	defer func() { _ = hc.Close() }()
	_ = hc.SetDeadline(time.Now().Add(handshakeTimeout))
	_, _, err = hc.(*net.UnixConn).WriteMsgUnix([]byte{0}, syscall.UnixRights(int(f.Fd())), nil)
	if err != nil {
		return err
	}
	// The relay answers once it holds the descriptor.
	if _, err := io.ReadFull(hc, make([]byte, 1)); err != nil {
		return fmt.Errorf("the target relay did not take the connection: %w", err)
	}
	return nil
}

// routeLine is the plaintext line that routes a connection to the target
// relay of the token whose hash is tokenHash.
func routeLine(tokenHash string) string { return routePrefix + tokenHash + "\n" }

// readLine reads a line of at most 256 bytes, one byte at a time: nothing
// after it may be consumed here.
func readLine(c io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < 256 {
		if _, err := io.ReadFull(c, b); err != nil {
			return string(line), err
		}
		if b[0] == '\n' {
			return string(line), nil
		}
		line = append(line, b[0])
	}
	return string(line), errors.New("line too long")
}

// Dial connects to endpoint's router, is routed to the target relay of
// its token, and, inside TLS with conf (ClientConfig), presents the token
// for machineID and the migration attempt. The connection then carries
// the stream. Only the token's hash goes in the clear; the token goes only
// to a relay whose certificate the CA issued for the endpoint's host.
func Dial(ctx context.Context, endpoint, machineID, attempt string, conf *tls.Config) (net.Conn, error) {
	hostport, token, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	return dialRouted(ctx, hostport, HashToken(token), token, machineID, attempt, conf)
}

// dialRouted is Dial with the route and the token apart (tests forge one).
func dialRouted(ctx context.Context, hostport, tokenHash, token, machineID, attempt string, conf *tls.Config) (net.Conn, error) {
	if machineID == "" || strings.ContainsAny(machineID, " \n") || attempt == "" || strings.ContainsAny(attempt, " \n") {
		return nil, fmt.Errorf("migration relay: invalid machine id %q or attempt %q", machineID, attempt)
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, fmt.Errorf("migration endpoint: %w", err)
	}
	d := net.Dialer{Timeout: handshakeTimeout}
	raw, err := d.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return nil, fmt.Errorf("migration relay %s: %w", hostport, err)
	}
	fail := func(err error) (net.Conn, error) {
		_ = raw.Close()
		return nil, fmt.Errorf("migration relay %s: %w", hostport, err)
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))
	if _, err := io.WriteString(raw, routeLine(tokenHash)); err != nil {
		return fail(err)
	}
	if err := readAnswer(raw); err != nil {
		return fail(err)
	}
	conf = conf.Clone()
	conf.ServerName = host
	c := tls.Client(raw, conf)
	if err := c.HandshakeContext(ctx); err != nil {
		return fail(err)
	}
	if _, err := io.WriteString(c, handshake+token+" "+machineID+" "+attempt+"\n"); err != nil {
		return fail(err)
	}
	if err := readAnswer(c); err != nil {
		return fail(err)
	}
	_ = raw.SetDeadline(time.Time{})
	return c, nil
}

// readAnswer reads "OK" or "ERR <reason>".
func readAnswer(c io.Reader) error {
	answer, err := readLine(c)
	if err != nil {
		return err
	}
	if answer != "OK" {
		return fmt.Errorf("refused: %s", strings.TrimPrefix(answer, "ERR "))
	}
	return nil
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
