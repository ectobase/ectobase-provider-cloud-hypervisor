// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// The relay roles.
const (
	RoleSource = "source"
	RoleTarget = "target"
)

// The files a relay keeps in its VM's directory.
const (
	// RelayConfigFile is the relay's RelayConfig (0600: it holds the
	// endpoint, token and all, and the host's key). The relay removes it
	// once it has read it.
	RelayConfigFile = "relay.json"
	// HandoffSocket is a target relay's socket for the router.
	HandoffSocket = "handoff.sock"
	// ForwardedFile is recorded before Complete goes to the target;
	// AckedFile after the target's OK came back, before the VMM has it.
	ForwardedFile = "complete-forwarded"
	AckedFile     = "complete-acked"
	// DeliveredFile is recorded once the OK is in the VMM's connection, before
	// the relay thaws the VMM.
	DeliveredFile = "complete-delivered"
	// ClaimedFile is recorded when a target relay admitted its source.
	ClaimedFile = "relay-claimed"
	// AttemptFile is the attempt a target's receive is bound to
	// (BindAttempt): its relay admits a source of that attempt only.
	AttemptFile = "receive-attempt"
	// ReceivedPausedFile is recorded by a target relay once its VMM holds
	// the received guest, paused, and before the source hears so. It holds
	// the attempt.
	ReceivedPausedFile = "received-paused"
	// receiveLockFile serializes BindAttempt with a relay's claim.
	receiveLockFile = "receive.lock"
	// StatusFile is the relay's last word (RelayStatus).
	StatusFile = "relay-status"
)

// DefaultAcceptTimeout bounds a source relay's wait for its VMM.
const DefaultAcceptTimeout = 30 * time.Second

// RelayConfig configures a relay process (Run): one migration's half.
type RelayConfig struct {
	Role string `json:"role"`
	// TLS is the host's certificate and key, and the CAs, as the daemon found them
	// when the migration started.
	TLS TLS `json:"tls"`
	// MachineID and Epoch name the migrating machine.
	MachineID string `json:"machineID"`
	Epoch     int64  `json:"epoch"`
	// Socket is the VMM's side, relative to the VM's directory: the
	// source relay listens on it (relay.sock), the target relay connects
	// to it (migrate.sock).
	Socket string `json:"socket"`
	// Endpoint is the source's target endpoint, token and all.
	Endpoint string `json:"endpoint,omitempty"`
	// Attempt is the migration attempt a source relay presents to the
	// target. A target relay reads its bound attempt from AttemptFile.
	Attempt string `json:"attempt,omitempty"`
	// AcceptTimeout bounds the source's wait for its VMM.
	AcceptTimeout time.Duration `json:"acceptTimeout,omitempty"`
	// TokenHash and Expires are the target's token.
	TokenHash string    `json:"tokenHash,omitempty"`
	Expires   time.Time `json:"expires,omitzero"`
	// VMM is the source VMM's unit: the source relay freezes it before it
	// forwards Complete, and thaws it once the target's OK is in its
	// connection. Without an OK it stays frozen: closing the connection, or
	// the relay's death, then cannot make the VMM resume the guest.
	VMM *launcher.UnitRef `json:"vmm,omitempty"`
	// Test changes the source relay for tests only.
	Test RelayTest `json:"test,omitzero"`
}

// RelayTest are the source relay's test hooks.
type RelayTest struct {
	// Rate limits the writes to the target to Rate bytes per second.
	Rate int `json:"rate,omitempty"`
	// DropAfterComplete closes the connection to the target right after
	// Complete was written to it: the answer is lost.
	DropAfterComplete bool `json:"dropAfterComplete,omitempty"`
}

// RelayStatus is a relay's last word, in StatusFile.
type RelayStatus struct {
	Message string `json:"message"`
	// Stranded: Complete was forwarded and its answer lost; the source
	// relay holds the VMM's connection, so the source stays paused.
	Stranded bool `json:"stranded,omitempty"`
}

// WriteRelayConfig writes cfg to dir's RelayConfigFile, mode 0600.
func WriteRelayConfig(dir string, cfg RelayConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return vmstate.WriteFileAtomic(filepath.Join(dir, RelayConfigFile), data)
}

// TakeRelayConfig reads the RelayConfig at path and removes it, for a VM's directory
// outlives its migrations by far, and the host's key is not to stay in it.
func TakeRelayConfig(path string) (RelayConfig, error) {
	var cfg RelayConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := os.Remove(path); err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// DropRelayConfig removes the RelayConfig in dir that no relay has taken, also one that was
// only half written when the daemon died, and reports whether there was one.
func DropRelayConfig(dir string) (bool, error) {
	parts, err := filepath.Glob(filepath.Join(dir, vmstate.TemporaryOf(RelayConfigFile)))
	if err != nil {
		return false, err
	}
	dropped := false
	for _, f := range append(parts, filepath.Join(dir, RelayConfigFile)) {
		switch err := os.Remove(f); {
		case err == nil:
			dropped = true
		case !errors.Is(err, os.ErrNotExist):
			return dropped, err
		}
	}
	return dropped, nil
}

// ReadStatus reads dir's relay status; os.ErrNotExist when there is none.
func ReadStatus(dir string) (RelayStatus, error) {
	var st RelayStatus
	data, err := os.ReadFile(filepath.Join(dir, StatusFile))
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(data, &st)
	return st, err
}

func writeStatus(dir string, st RelayStatus) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return vmstate.WriteFileAtomic(filepath.Join(dir, StatusFile), data)
}

// mark records the marker name in dir durably.
func mark(dir, name string) error {
	return vmstate.WriteFileAtomic(filepath.Join(dir, name), []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"))
}

// errStranded ends a stranded source relay (only when its ctx ends).
var errStranded = errors.New("migration relay: stranded after Complete")

// Main is the ectobase-ch-relay command: args is the path of the
// RelayConfig, in the VM's directory, which is the working directory. It
// returns the exit status.
func Main(args []string) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if len(args) != 1 {
		log.Error("usage: ectobase-ch-relay <relay.json>")
		return 2
	}
	path, err := filepath.Abs(args[0])
	if err != nil {
		log.Error("relay config", "error", err)
		return 2
	}
	cfg, err := TakeRelayConfig(path)
	if err != nil {
		log.Error("relay config", "error", err)
		return 2
	}
	if cfg.Role == RoleSource {
		// A stranded source relay holds its VMM: only SIGKILL (DeleteMachine)
		// ends it, and the VMM is frozen by then.
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	}
	if err := Run(context.Background(), filepath.Dir(path), cfg, log); err != nil {
		log.Error("migration relay", "role", cfg.Role, "machine", cfg.MachineID, "error", err)
		return 1
	}
	return 0
}

// Run is one migration's relay half in dir, the VM's directory: a source
// relay (listen on Socket for the VMM, dial the target, RelaySource) or a
// target relay (ServeTarget on HandoffSocket). It records its markers and
// its RelayStatus in dir. A source relay stranded after Complete never
// returns before ctx ends, and keeps the VMM's connection open.
func Run(ctx context.Context, dir string, cfg RelayConfig, log *slog.Logger) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var err error
	switch cfg.Role {
	case RoleSource:
		err = runSource(ctx, dir, cfg, log)
	case RoleTarget:
		err = runTarget(ctx, dir, cfg, log)
	default:
		return fmt.Errorf("migration relay: unknown role %q", cfg.Role)
	}
	if err != nil && !errors.Is(err, errStranded) {
		if serr := writeStatus(dir, RelayStatus{Message: err.Error()}); serr != nil {
			log.Error("migration relay: recording the status", "error", serr)
		}
	}
	return err
}

func runTarget(ctx context.Context, dir string, cfg RelayConfig, log *slog.Logger) error {
	conf, err := cfg.TLS.Server()
	if err != nil {
		return err
	}
	ln, err := ListenHandoff(filepath.Join(dir, HandoffSocket))
	if err != nil {
		return err
	}
	return ServeTarget(ctx, ln, TargetConfig{
		TokenHash: cfg.TokenHash, MachineID: cfg.MachineID, Epoch: cfg.Epoch, Expires: cfg.Expires,
		Socket: filepath.Join(dir, cfg.Socket), TLS: conf, Log: log,
		Claimed:        func(attempt string) error { return claimAttempt(dir, attempt) },
		ReceivedPaused: func() error { return markReceivedPaused(dir) },
	})
}

// vmmControl freezes and thaws the source VMM's unit (launcher.Control).
type vmmControl interface {
	Freeze(ctx context.Context) error
	Thaw(ctx context.Context) error
}

// newControl connects to the source VMM's manager; tests replace it.
var newControl = func(ctx context.Context, ref launcher.UnitRef) (vmmControl, error) {
	c, err := launcher.NewControl(ctx, ref)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// freezeTimeout bounds the freeze of the source VMM before Complete.
var freezeTimeout = 10 * time.Second

// freezeBounded freezes the source VMM before Complete leaves. It runs
// under the relay's state lock (Markers.Forwarded), so a manager that does
// not answer must not hold the relay: past freezeTimeout, or on an error,
// it thaws the VMM (best effort, also bounded) and fails, and Complete is
// not forwarded. That is safe: the source runs on and the migration ends
// FAILED. A freeze that completes after the timeout is thawed once it
// has (the daemon also thaws a frozen VMM whose relay ended without
// complete-forwarded).
func freezeBounded(ctx context.Context, ctl vmmControl, log *slog.Logger) error {
	ctx = context.WithoutCancel(ctx)
	timeout := freezeTimeout
	fctx, cancel := context.WithTimeout(ctx, timeout)
	done := make(chan error, 1)
	go func() { done <- ctl.Freeze(fctx) }()
	select {
	case err := <-done:
		cancel()
		if err == nil {
			return nil
		}
		thawBounded(ctx, ctl, timeout, log)
		return fmt.Errorf("freezing the source VMM: %w", err)
	case <-fctx.Done():
		go func() {
			// Thawed whatever the late freeze answers.
			log.Warn("migration relay: the freeze answered after its deadline; thawing the VMM", "error", <-done)
			cancel()
			thawBounded(ctx, ctl, timeout, log)
		}()
		thawBounded(ctx, ctl, timeout, log)
		return fmt.Errorf("freezing the source VMM: no answer within %v", timeout)
	}
}

// thawBounded thaws the source VMM, waiting at most timeout; a
// failure is only logged.
func thawBounded(ctx context.Context, ctl vmmControl, timeout time.Duration, log *slog.Logger) {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ctl.Thaw(tctx) }()
	select {
	case err := <-done:
		if err != nil {
			log.Error("migration relay: thawing the VMM", "error", err)
		}
	case <-tctx.Done():
		log.Error("migration relay: thawing the VMM", "error", fmt.Sprintf("no answer within %v", timeout))
	}
}

func runSource(ctx context.Context, dir string, cfg RelayConfig, log *slog.Logger) error {
	conf, err := cfg.TLS.Client()
	if err != nil {
		return err
	}
	var ctl vmmControl
	if cfg.VMM != nil {
		// Connected first: a relay that cannot freeze its VMM sends nothing.
		if ctl, err = newControl(ctx, *cfg.VMM); err != nil {
			return err
		}
	}
	sock := filepath.Join(dir, cfg.Socket)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return err
	}
	timeout := cfg.AcceptTimeout
	if timeout == 0 {
		timeout = DefaultAcceptTimeout
	}
	_ = ln.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	// The VMM first, then the target: a send that never starts spends no
	// token.
	vmm, err := ln.Accept()
	stop()
	_ = ln.Close()
	if err != nil {
		return fmt.Errorf("migration relay: the VMM did not connect: %w", err)
	}
	remote, err := Dial(ctx, cfg.Endpoint, cfg.MachineID, cfg.Attempt, conf)
	if err != nil {
		_ = vmm.Close()
		return err
	}
	if cfg.Test.Rate > 0 {
		remote = slowConn{Conn: remote, rate: cfg.Test.Rate}
	}
	if cfg.Test.DropAfterComplete {
		remote = newDropAfterComplete(remote)
	}
	log.Info("migration relay: sending", "machine", cfg.MachineID)
	thaw := func() error {
		if ctl == nil {
			return nil
		}
		return ctl.Thaw(context.WithoutCancel(ctx))
	}
	res := RelaySource(vmm, remote, Markers{
		// Frozen before Complete leaves: from then on the VMM never acts
		// on a lost answer, whatever becomes of this process.
		Forwarded: func() error {
			if ctl != nil {
				if err := freezeBounded(ctx, ctl, log); err != nil {
					return err
				}
			}
			if err := mark(dir, ForwardedFile); err != nil {
				_ = thaw()
				return err
			}
			return nil
		},
		Acked: func() error { return mark(dir, AckedFile) },
		// The OK is in the frozen VMM's connection: thawed, it reads it.
		Delivered: func() error {
			if err := mark(dir, DeliveredFile); err != nil {
				log.Error("migration relay: recording complete-delivered", "error", err)
				return err
			}
			if err := thaw(); err != nil {
				log.Error("migration relay: thawing the VMM", "error", err)
				return err
			}
			return nil
		},
	})
	switch {
	case res.Stranded:
		msg := fmt.Sprintf("Complete was forwarded to the target and its answer was lost (%v): the source VMM stays frozen", res.Err)
		log.Error("migration relay: stranded", "machine", cfg.MachineID, "error", res.Err)
		if err := writeStatus(dir, RelayStatus{Message: msg, Stranded: true}); err != nil {
			log.Error("migration relay: recording the status", "error", err)
		}
		// Hold the VMM's connection: closing it resumes the source.
		<-ctx.Done()
		return errStranded
	case res.Acked:
		return writeStatus(dir, RelayStatus{Message: "the target acknowledged Complete"})
	case res.Err != nil:
		return res.Err
	}
	return writeStatus(dir, RelayStatus{Message: "the stream ended"})
}

// slowConn writes at most rate bytes per second (RelayTest.Rate).
type slowConn struct {
	net.Conn
	rate int
}

func (c slowConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	time.Sleep(time.Duration(n) * time.Second / time.Duration(c.rate))
	return n, err
}

// dropAfterComplete loses the target's answer to Complete
// (RelayTest.DropAfterComplete): it marks itself dropped before it writes a
// Complete header, and closes the connection after. From the mark on, Read
// fails: on loopback the target's OK can arrive before the Close, and a Read
// that returned it would ack the migration instead of stranding it.
type dropAfterComplete struct {
	net.Conn
	dropped atomic.Bool
}

func newDropAfterComplete(c net.Conn) net.Conn { return &dropAfterComplete{Conn: c} }

func (c *dropAfterComplete) Write(b []byte) (int, error) {
	complete := false
	if len(b) == headerLen {
		cmd := binary.LittleEndian.Uint16(b)
		complete = cmd == cmdComplete || cmd == cmdCompletePaused
	}
	if complete {
		c.dropped.Store(true)
	}
	n, err := c.Conn.Write(b)
	if complete {
		_ = c.Close()
	}
	return n, err
}

// Read discards what arrives once the mark is set, also what a Read that
// was already waiting returns.
func (c *dropAfterComplete) Read(b []byte) (int, error) {
	if c.dropped.Load() {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(b)
	if c.dropped.Load() {
		return 0, net.ErrClosed
	}
	return n, err
}

// ErrClaimed refuses BindAttempt of a receive a source claimed already.
var ErrClaimed = errors.New("migration relay: a source claimed the receive")

// withReceiveLock runs fn holding dir's receive lock, which serializes
// BindAttempt with a target relay's claim.
func withReceiveLock(dir string, fn func() error) error {
	f, err := os.OpenFile(filepath.Join(dir, receiveLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // and the lock with it
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return fn()
}

// BindAttempt binds the receive in dir to attempt: its target relay admits
// a source of that attempt only. A receive a source claimed keeps its
// attempt: ErrClaimed.
func BindAttempt(dir, attempt string) error {
	return withReceiveLock(dir, func() error {
		switch _, err := os.Stat(filepath.Join(dir, ClaimedFile)); {
		case err == nil:
			return ErrClaimed
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
		return vmstate.WriteFileAtomic(filepath.Join(dir, AttemptFile), []byte(attempt+"\n"))
	})
}

// ReadAttempt is the attempt the receive in dir is bound to.
func ReadAttempt(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, AttemptFile))
	if err != nil {
		return "", err
	}
	a := strings.TrimSpace(string(data))
	if a == "" {
		return "", fmt.Errorf("%s is empty", AttemptFile)
	}
	return a, nil
}

// claimAttempt admits a source of attempt to the receive in dir: the
// attempt must be the bound one (ErrOtherAttempt otherwise), and the claim
// is recorded under the receive lock, so a BindAttempt never rebinds a
// claimed receive.
func claimAttempt(dir, attempt string) error {
	return withReceiveLock(dir, func() error {
		bound, err := ReadAttempt(dir)
		if err != nil {
			return err
		}
		if bound != attempt {
			return ErrOtherAttempt
		}
		return mark(dir, ClaimedFile)
	})
}

// markReceivedPaused records ReceivedPausedFile in dir, with the bound
// attempt.
func markReceivedPaused(dir string) error {
	attempt, err := ReadAttempt(dir)
	if err != nil {
		return err
	}
	return vmstate.WriteFileAtomic(filepath.Join(dir, ReceivedPausedFile), []byte(attempt+"\n"))
}

// ReadReceivedPaused reports whether the target relay in dir recorded its
// VMM holding the received guest, paused, and for which attempt.
func ReadReceivedPaused(dir string) (attempt string, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, ReceivedPausedFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(data)), true, nil
}
