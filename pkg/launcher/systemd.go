// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package launcher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
)

// The defaults of SystemdOptions.
const (
	DefaultPrefix      = "ectobase-vm-"
	DefaultSlice       = "ectobase-vms.slice"
	DefaultStopTimeout = 10 * time.Second
)

// D-Bus error names systemd answers.
const (
	errUnitExists = "org.freedesktop.systemd1.UnitExists"
	errNoSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"
	errNotLoaded  = "org.freedesktop.systemd1.LoadFailed"
)

// The ExecMainCode values (waitid's si_code).
const (
	cldExited = 1
	cldKilled = 2
	cldDumped = 3
)

// dbusConn is the part of go-systemd's connection Systemd uses.
type dbusConn interface {
	StartTransientUnitContext(ctx context.Context, name, mode string, properties []sd.Property, ch chan<- string) (int, error)
	StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	KillUnitWithTarget(ctx context.Context, unit string, target sd.Who, signal int32) error
	ResetFailedUnitContext(ctx context.Context, name string) error
	GetUnitPropertiesContext(ctx context.Context, unit string) (map[string]any, error)
	GetUnitTypePropertiesContext(ctx context.Context, unit, unitType string) (map[string]any, error)
	ListUnitsByPatternsContext(ctx context.Context, states, patterns []string) ([]sd.UnitStatus, error)
	Close()
}

// SystemdOptions configure NewSystemd.
type SystemdOptions struct {
	// User connects to the calling user's manager instead of the system's.
	User bool
	// Prefix starts every unit name: <Prefix><id>.service. Default
	// DefaultPrefix. Two providers on one manager need distinct prefixes.
	Prefix string
	// Slice holds the units. Default DefaultSlice.
	Slice string
	// StopTimeout is how long Stop waits for the process to exit after
	// SIGTERM before SIGKILL. Default DefaultStopTimeout.
	StopTimeout time.Duration
}

// Systemd runs each VMM in a transient service unit: RemainAfterExit=yes,
// so an exited VMM's unit stays with its exit status until Stop;
// KillMode=mixed; no restart.
type Systemd struct {
	conn dbusConn
	o    SystemdOptions
}

func (o SystemdOptions) withDefaults() SystemdOptions {
	if o.Prefix == "" {
		o.Prefix = DefaultPrefix
	}
	if o.Slice == "" {
		o.Slice = DefaultSlice
	}
	if o.StopTimeout == 0 {
		o.StopTimeout = DefaultStopTimeout
	}
	return o
}

// NewSystemd connects to the system's (or the user's) manager. The
// connection outlives ctx: go-systemd closes a connection when the context
// it was made with ends, so it gets ctx without its cancellation.
func NewSystemd(ctx context.Context, o SystemdOptions) (*Systemd, error) {
	var (
		conn *sd.Conn
		err  error
	)
	ctx = context.WithoutCancel(ctx)
	if o.User {
		conn, err = sd.NewUserConnectionContext(ctx)
	} else {
		conn, err = sd.NewSystemConnectionContext(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("connecting to systemd: %w", err)
	}
	return newSystemd(conn, o), nil
}

func newSystemd(conn dbusConn, o SystemdOptions) *Systemd {
	return &Systemd{conn: conn, o: o.withDefaults()}
}

// Close closes the D-Bus connection. The units keep running.
func (s *Systemd) Close() { s.conn.Close() }

// Unit is the unit name of id.
func (s *Systemd) Unit(id string) string { return s.o.Prefix + id + ".service" }

func dbusName(err error) string {
	var e godbus.Error
	if errors.As(err, &e) {
		return e.Name
	}
	return ""
}

// wait waits for a job's result.
func wait(ctx context.Context, what string, ch <-chan string) error {
	select {
	case result := <-ch:
		if result != "done" {
			return fmt.Errorf("%s: job %s", what, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Systemd) Start(ctx context.Context, id string, spec Spec) error {
	if len(spec.Argv) == 0 || !strings.HasPrefix(spec.Argv[0], "/") {
		return fmt.Errorf("launcher: argv[0] must be an absolute path, got %q", spec.Argv)
	}
	unit := s.Unit(id)
	props := []sd.Property{
		sd.PropDescription("ectobase VM " + id),
		sd.PropExecStart(spec.Argv, false),
		sd.PropSlice(s.o.Slice),
		sd.PropRemainAfterExit(true),
		{Name: "KillMode", Value: godbus.MakeVariant("mixed")},
		{Name: "TimeoutStopUSec", Value: godbus.MakeVariant(uint64(s.o.StopTimeout / time.Microsecond))},
	}
	if spec.Dir != "" {
		props = append(props, sd.Property{Name: "WorkingDirectory", Value: godbus.MakeVariant(spec.Dir)})
	}
	if l := spec.Limits; l.MemoryMax > 0 {
		props = append(props, sd.Property{Name: "MemoryMax", Value: godbus.MakeVariant(l.MemoryMax)})
	}
	if l := spec.Limits; l.CPUQuota > 0 {
		props = append(props, sd.Property{Name: "CPUQuotaPerSecUSec", Value: godbus.MakeVariant(uint64(l.CPUQuota / time.Microsecond))})
	}
	if l := spec.Limits; l.CPUWeight > 0 {
		props = append(props, sd.Property{Name: "CPUWeight", Value: godbus.MakeVariant(l.CPUWeight)})
	}
	ch := make(chan string, 1)
	if _, err := s.conn.StartTransientUnitContext(ctx, unit, "fail", props, ch); err != nil {
		if dbusName(err) == errUnitExists {
			return ErrExists
		}
		return fmt.Errorf("starting %s: %w", unit, err)
	}
	return wait(ctx, "starting "+unit, ch)
}

func (s *Systemd) Stop(ctx context.Context, id string) error {
	unit := s.Unit(id)
	ch := make(chan string, 1)
	if _, err := s.conn.StopUnitContext(ctx, unit, "replace", ch); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("stopping %s: %w", unit, err)
		}
	} else if err := wait(ctx, "stopping "+unit, ch); err != nil {
		return err
	}
	// A failed unit stays loaded until reset.
	if err := s.conn.ResetFailedUnitContext(ctx, unit); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("resetting %s: %w", unit, err)
		}
	}
	return nil
}

func (s *Systemd) Kill(ctx context.Context, id string) error {
	unit := s.Unit(id)
	if err := s.conn.KillUnitWithTarget(ctx, unit, sd.All, int32(syscall.SIGKILL)); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("killing %s: %w", unit, err)
		}
	}
	return s.Stop(ctx, id)
}

// asInt reads an integer D-Bus property of any width.
func asInt(v any) int64 {
	switch n := v.(type) {
	case int32:
		return int64(n)
	case uint32:
		return int64(n)
	case int64:
		return n
	case uint64:
		return int64(n)
	case int:
		return int64(n)
	}
	return 0
}

func (s *Systemd) Status(ctx context.Context, id string) (Status, error) {
	unit := s.Unit(id)
	u, err := s.conn.GetUnitPropertiesContext(ctx, unit)
	if err != nil {
		return Status{}, fmt.Errorf("reading %s: %w", unit, err)
	}
	if u["LoadState"] != "loaded" {
		return Status{State: Unknown}, nil
	}
	switch u["ActiveState"] {
	case "active", "activating", "reloading", "deactivating":
		if u["SubState"] != "exited" {
			return Status{State: Running}, nil
		}
	}
	p, err := s.conn.GetUnitTypePropertiesContext(ctx, unit, "Service")
	if err != nil {
		return Status{}, fmt.Errorf("reading %s: %w", unit, err)
	}
	st := Status{State: Exited}
	switch asInt(p["ExecMainCode"]) {
	case cldKilled, cldDumped:
		st.Signal = int(asInt(p["ExecMainStatus"]))
	case cldExited:
		st.ExitCode = int(asInt(p["ExecMainStatus"]))
	}
	return st, nil
}

func (s *Systemd) List(ctx context.Context) ([]string, error) {
	units, err := s.conn.ListUnitsByPatternsContext(ctx, nil, []string{s.o.Prefix + "*.service"})
	if err != nil {
		return nil, fmt.Errorf("listing units: %w", err)
	}
	var ids []string
	for _, u := range units {
		if u.LoadState != "loaded" {
			continue
		}
		ids = append(ids, strings.TrimSuffix(strings.TrimPrefix(u.Name, s.o.Prefix), ".service"))
	}
	return ids, nil
}
