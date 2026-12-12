// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxTargetHandshakes bounds the TLS handshakes a target relay runs at
// once.
const maxTargetHandshakes = 8

// TargetConfig is a target relay's: one token, for one machine.
type TargetConfig struct {
	// TokenHash is HashToken of the token it admits.
	TokenHash string
	MachineID string
	Epoch     int64
	Expires   time.Time
	// Socket is the target VMM's receive socket (unix).
	Socket string
	// TLS is the host's server config (ServerConfig).
	TLS *tls.Config
	// Claimed records the claim durably; it runs before the source gets
	// its OK. An error refuses the claim.
	Claimed func() error
	Log     *slog.Logger
}

// ListenHandoff listens on the unix socket path for the router's
// connections, replacing a stale socket.
func ListenHandoff(path string) (*net.UnixListener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// errBurned ends a target relay whose token was presented for another
// machine, or after it expired.
var errBurned = errors.New("migration relay: the token is burned")

// ServeTarget is a target relay: it takes the connections the router
// hands over on ln, serves each TLS, and admits the first that presents
// the token for the machine: the claim is recorded, ln closed, and the
// stream spliced to the VMM's socket until it ends. It returns nil after
// that stream, errBurned when the token was burned, or ctx's error.
//
// When the source's side ends, the VMM's side is only half-closed: the
// VMM may still answer (its OK to Complete), and cloud-hypervisor shuts a
// received VM down when that answer cannot be written.
func ServeTarget(ctx context.Context, ln *net.UnixListener, cfg TargetConfig) error {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	t := &targetRelay{cfg: cfg, ln: ln, slots: make(chan struct{}, maxTargetHandshakes), end: make(chan error, 1)}
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	defer func() { _ = ln.Close() }()
	for {
		hc, err := ln.AcceptUnix()
		if err != nil {
			// ln is closed: by a claim, whose stream may go on, by a
			// burn, or by ctx.
			select {
			case err := <-t.end:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		c, err := receiveConn(hc)
		_ = hc.Close()
		if err != nil {
			cfg.Log.Debug("migration relay: a handoff", "error", err)
			continue
		}
		select {
		case t.slots <- struct{}{}:
		default:
			cfg.Log.Debug("migration relay: too many handshakes", "peer", c.RemoteAddr())
			_ = c.Close()
			continue
		}
		go t.handle(c)
	}
}

type targetRelay struct {
	cfg   TargetConfig
	ln    *net.UnixListener
	slots chan struct{}
	// end carries the relay's end, after which ln is closed.
	end chan error

	mu   sync.Mutex
	done bool // claimed or burned
}

// receiveConn takes the connection the router passes on hc and tells it
// so.
func receiveConn(hc *net.UnixConn) (net.Conn, error) {
	_ = hc.SetDeadline(time.Now().Add(handshakeTimeout))
	oob := make([]byte, syscall.CmsgSpace(4))
	_, oobn, _, _, err := hc.ReadMsgUnix(make([]byte, 1), oob)
	if err != nil {
		return nil, err
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		return nil, fmt.Errorf("no descriptor: %v", err)
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
		return nil, fmt.Errorf("no descriptor: %v", err)
	}
	f := os.NewFile(uintptr(fds[0]), "migration")
	defer func() { _ = f.Close() }()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}
	if _, err := hc.Write([]byte{0}); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// finish ends the relay with err once.
func (t *targetRelay) finish(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.done = true
	select {
	case t.end <- err:
	default:
	}
	_ = t.ln.Close()
}

// claim decides on a presented token: "" admits it (once).
func (t *targetRelay) claim(token, machineID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done || subtle.ConstantTimeCompare([]byte(HashToken(token)), []byte(t.cfg.TokenHash)) != 1 {
		return "unknown token"
	}
	t.done = true
	switch {
	case time.Now().After(t.cfg.Expires):
		return "expired token"
	case machineID != t.cfg.MachineID:
		return "the token is for another machine"
	}
	return ""
}

// release undoes a claim that could not go on (the record failed): the
// token is not spent.
func (t *targetRelay) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.done = false
}

// handle serves one handed-over connection. Refused handshakes log at
// Debug.
func (t *targetRelay) handle(raw net.Conn) {
	slot := true
	release := func() {
		if slot {
			slot = false
			<-t.slots
		}
	}
	defer release()
	log := t.cfg.Log
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))
	if _, err := io.WriteString(raw, "OK\n"); err != nil {
		_ = raw.Close()
		return
	}
	c := tls.Server(raw, t.cfg.TLS)
	if err := c.Handshake(); err != nil {
		log.Debug("migration relay: TLS", "peer", raw.RemoteAddr(), "error", err)
		_ = c.Close()
		return
	}
	line, err := readLine(c)
	token, machineID, ok := strings.Cut(strings.TrimPrefix(line, handshake), " ")
	if err != nil || !strings.HasPrefix(line, handshake) || !ok || token == "" || machineID == "" {
		log.Debug("migration relay: bad handshake", "peer", raw.RemoteAddr())
		_, _ = io.WriteString(c, "ERR bad handshake\n")
		_ = c.Close()
		return
	}
	if why := t.claim(token, machineID); why != "" {
		log.Debug("migration relay: refused", "peer", raw.RemoteAddr(), "machine", machineID, "error", why)
		_, _ = io.WriteString(c, "ERR "+why+"\n")
		_ = c.Close()
		if why != "unknown token" {
			t.finish(errBurned)
		}
		return
	}
	vmm, err := net.Dial("unix", t.cfg.Socket)
	if err != nil {
		log.Error("migration relay: the target VMM", "machine", t.cfg.MachineID, "error", err)
		_, _ = io.WriteString(c, "ERR the target is not receiving\n")
		_ = c.Close()
		t.finish(fmt.Errorf("migration relay: the target VMM: %w", err))
		return
	}
	if err := t.cfg.Claimed(); err != nil {
		log.Error("migration relay: recording the claim", "machine", t.cfg.MachineID, "error", err)
		_, _ = io.WriteString(c, "ERR the target cannot record the claim\n")
		_ = c.Close()
		_ = vmm.Close()
		t.release()
		return
	}
	_ = t.ln.Close() // no more claims
	log.Info("migration relay: claimed", "peer", raw.RemoteAddr(), "machine", t.cfg.MachineID, "epoch", t.cfg.Epoch)
	if _, err := io.WriteString(c, "OK\n"); err != nil {
		_ = c.Close()
		_ = vmm.Close()
		t.finish(fmt.Errorf("migration relay: %w", err))
		return
	}
	_ = raw.SetDeadline(time.Time{})
	release()
	spliceToVMM(c, vmm.(*net.UnixConn))
	t.finish(nil)
}

// spliceToVMM carries the stream between the source (src) and the target
// VMM until the VMM ends it. When the source's side ends first, the VMM's
// side is half-closed, and what the VMM still writes is taken and
// dropped.
func spliceToVMM(src net.Conn, vmm *net.UnixConn) {
	toVMM := make(chan struct{})
	go func() {
		defer close(toVMM)
		_, _ = io.Copy(vmm, src)
		_ = vmm.CloseWrite()
	}()
	if _, err := io.Copy(src, vmm); err != nil {
		_, _ = io.Copy(io.Discard, vmm)
	}
	_ = src.Close()
	_ = vmm.Close()
	<-toVMM
}
