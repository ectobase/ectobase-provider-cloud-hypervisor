// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package launcher

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"syscall"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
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
	FreezeUnit(ctx context.Context, unit string) error
	ThawUnit(ctx context.Context, unit string) error
	Connected() bool
	Close()
}

// SystemdOptions configure NewSystemd.
type SystemdOptions struct {
	// User connects to the calling user's manager instead of the system's.
	User bool
	// Private connects to the system manager over systemd's own socket,
	// /run/systemd/private (root only), instead of the D-Bus system bus:
	// for a host without a D-Bus broker, such as a kind node.
	Private bool
	// Prefix starts every unit name: <Prefix><id>.service. Default
	// DefaultPrefix. Two providers on one manager need distinct prefixes,
	// and distinct slices: prefixes can nest (ectobase-vm- and
	// ectobase-vm-x- both name ectobase-vm-x-a.service, for machines x-a
	// and a), and the slice tells their units apart: List leaves out, and
	// Stop and Kill refuse (ErrForeign), a unit of another slice.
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
//
// It redials a D-Bus connection that was lost (the manager restarted, or
// the bus went away): before a call when the connection is gone, and once
// for a call that failed because it was lost. A Start retried that way may
// answer ErrExists for the unit it started itself.
type Systemd struct {
	mu     sync.Mutex
	conn   dbusConn
	closed bool
	// dial makes a new connection; nil never redials.
	dial func(context.Context) (dbusConn, error)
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
// it was made with ends, so it gets ctx without its cancellation; so do
// the redials.
func NewSystemd(ctx context.Context, o SystemdOptions) (*Systemd, error) {
	dial := func(ctx context.Context) (dbusConn, error) {
		conn, err := connect(context.WithoutCancel(ctx), o.User, o.Private)
		if err != nil {
			return nil, fmt.Errorf("connecting to systemd: %w", err)
		}
		return conn, nil
	}
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	s := newSystemd(conn, o)
	s.dial = dial
	return s, nil
}

func newSystemd(conn dbusConn, o SystemdOptions) *Systemd {
	return &Systemd{conn: conn, o: o.withDefaults()}
}

// Close closes the D-Bus connection. The units keep running.
func (s *Systemd) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.conn.Close()
}

// current is the connection to call on, redialed when it was lost.
func (s *Systemd) current(ctx context.Context) (dbusConn, error) {
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	if c.Connected() {
		return c, nil
	}
	return s.redial(ctx, c)
}

// redial replaces lost, unless another call replaced it already.
func (s *Systemd) redial(ctx context.Context, lost dbusConn) (dbusConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dial == nil {
		return s.conn, nil
	}
	if s.conn != lost && s.conn.Connected() {
		return s.conn, nil
	}
	c, err := s.dial(context.WithoutCancel(ctx))
	if err != nil {
		return nil, err
	}
	s.conn.Close()
	s.conn = c
	return c, nil
}

// lostConnection reports whether err failed a call on c because the
// connection was lost: godbus fails pending calls with ErrClosed, or with
// the read error (EOF) that ended the connection.
func lostConnection(c dbusConn, err error) bool {
	return errors.Is(err, godbus.ErrClosed) || (dbusName(err) == "" && !c.Connected())
}

// call runs f on the connection, redialing it when it was lost, and
// retries f once when the connection was lost during the call.
func (s *Systemd) call(ctx context.Context, f func(dbusConn) error) error {
	c, err := s.current(ctx)
	if err != nil {
		return err
	}
	err = f(c)
	if err == nil || !lostConnection(c, err) {
		return err
	}
	s.mu.Lock()
	retry := !s.closed && s.dial != nil
	s.mu.Unlock()
	if !retry {
		return err
	}
	c, rerr := s.redial(ctx, c)
	if rerr != nil {
		return fmt.Errorf("%w (redialing: %v)", err, rerr)
	}
	return f(c)
}

// checkID refuses an id that cannot name a unit of this launcher: a
// machine's, its relay's, or the freezer check's.
func checkID(id string) error {
	if !unitID(id) {
		return fmt.Errorf("launcher: invalid id %q", id)
	}
	return nil
}

// unitID reports whether id names a unit of a launcher: a machine's, its
// relay's, or the freezer check's.
func unitID(id string) bool {
	_, relay := RelayOf(id)
	return vmstate.ValidID(id) || relay || id == FreezerCheckID
}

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

// stampMark separates a unit's description from its stamp.
const stampMark = " @stamp="

// description is the Description of unit id stamped with stamp.
func description(id, stamp string) string {
	if stamp == "" {
		return "ectobase VM " + id
	}
	return "ectobase VM " + id + stampMark + stamp
}

// stampOf is the stamp a Description carries, or "".
func stampOf(desc string) string {
	_, stamp, _ := strings.Cut(desc, stampMark)
	return stamp
}

func (s *Systemd) Start(ctx context.Context, id string, spec Spec) error {
	if err := checkID(id); err != nil {
		return err
	}
	if len(spec.Argv) == 0 || !strings.HasPrefix(spec.Argv[0], "/") {
		return fmt.Errorf("launcher: argv[0] must be an absolute path, got %q", spec.Argv)
	}
	unit := s.Unit(id)
	props := []sd.Property{
		sd.PropDescription(description(id, spec.Stamp)),
		sd.PropExecStart(spec.Argv, false),
		sd.PropSlice(s.o.Slice),
		sd.PropRemainAfterExit(true),
		// What tasks reads.
		{Name: "TasksAccounting", Value: godbus.MakeVariant(true)},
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
	if sb := spec.Sandbox; sb != nil {
		props = append(props, sandbox(sb)...)
	}
	if spec.OOMScoreAdjust != 0 {
		props = append(props, sd.Property{Name: "OOMScoreAdjust", Value: godbus.MakeVariant(int32(spec.OOMScoreAdjust))})
	}
	ch := make(chan string, 1)
	if err := s.call(ctx, func(c dbusConn) error {
		_, err := c.StartTransientUnitContext(ctx, unit, "fail", props, ch)
		return err
	}); err != nil {
		if dbusName(err) == errUnitExists {
			return ErrExists
		}
		return fmt.Errorf("starting %s: %w", unit, err)
	}
	return wait(ctx, "starting "+unit, ch)
}

func (s *Systemd) Stop(ctx context.Context, id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if err := s.ours(ctx, id); err != nil {
		return err
	}
	unit := s.Unit(id)
	// If this fails, so does the stop job, and Stop is repeated.
	_ = s.call(ctx, func(c dbusConn) error { return unstick(ctx, c, unit) })
	ch := make(chan string, 1)
	if err := s.call(ctx, func(c dbusConn) error {
		_, err := c.StopUnitContext(ctx, unit, "replace", ch)
		return err
	}); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("stopping %s: %w", unit, err)
		}
	} else if err := wait(ctx, "stopping "+unit, ch); err != nil {
		return err
	}
	// systemd gives a process up that its SIGKILL does not end, and calls the
	// unit failed. It stays loaded then, which is how its threads are found
	// again.
	if p, err := s.serviceProperties(ctx, unit); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("reading %s: %w", unit, err)
		}
	} else if n, err := tasks(p); err != nil {
		return fmt.Errorf("reading %s: %w", unit, err)
	} else if n > 0 {
		return fmt.Errorf("%s: %w: %d", unit, ErrLeft, n)
	}
	// A failed unit stays loaded until reset.
	if err := s.call(ctx, func(c dbusConn) error { return c.ResetFailedUnitContext(ctx, unit) }); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("resetting %s: %w", unit, err)
		}
	}
	return nil
}

func (s *Systemd) Kill(ctx context.Context, id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if err := s.ours(ctx, id); err != nil {
		return err
	}
	unit := s.Unit(id)
	if err := s.call(ctx, func(c dbusConn) error { return c.KillUnitWithTarget(ctx, unit, sd.All, int32(syscall.SIGKILL)) }); err != nil {
		if n := dbusName(err); n != errNoSuchUnit && n != errNotLoaded {
			return fmt.Errorf("killing %s: %w", unit, err)
		}
	}
	// A frozen unit's processes die of the SIGKILL only once thawed, and its
	// stop job fails ("frozen") until then. Thawed after the SIGKILL, they
	// run no more code of their own. A unit not frozen (or gone) refuses the
	// thaw, which is fine.
	_ = s.call(ctx, func(c dbusConn) error { return freezer(ctx, c, unit, c.ThawUnit) })
	// A process that SIGKILL ends is gone at once. systemd's stop job waits
	// four times StopTimeout for one that it does not.
	sctx, cancel := context.WithTimeout(ctx, s.o.StopTimeout)
	defer cancel()
	err := s.Stop(sctx, id)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%s: %w: it did not end within %s", unit, ErrLeft, s.o.StopTimeout)
	}
	return err
}

// errEnded: a unit's processes ended while they were frozen or thawed.
var errEnded = errors.New("the unit's processes ended meanwhile")

// endedPoll is how often freezer looks whether the unit's processes ended.
const endedPoll = 100 * time.Millisecond

// freezer calls do, FreezeUnit or ThawUnit of c, on unit. systemd answers once the kernel
// says that the unit's cgroup is frozen, or thawed. If the last process ends first, systemd
// removes the cgroup, never hears that, and never answers: that is errEnded.
func freezer(ctx context.Context, c dbusConn, unit string, do func(context.Context, string) error) error {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- do(dctx, unit) }()
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(endedPoll):
			if ended, err := noProcess(ctx, c, unit); err == nil && ended {
				return errEnded
			}
		}
	}
}

// noProcess reports whether systemd itself says that the loaded unit's process ended (its
// unit is "exited", or "failed" after a signal) and that no process is left: it has no cgroup
// any more, which systemd gives up only once it is empty.
func noProcess(ctx context.Context, c dbusConn, unit string) (bool, error) {
	u, err := c.GetUnitPropertiesContext(ctx, unit)
	if err != nil || u["SubState"] != "exited" && u["SubState"] != "failed" {
		return false, err
	}
	p, err := c.GetUnitTypePropertiesContext(ctx, unit, "Service")
	if err != nil {
		return false, err
	}
	return p["MainPID"] == uint32(0) && p["ControlGroup"] == "", nil
}

// unstick lets a unit stop whose processes ended while they were frozen or thawed (see
// freezer). It stays "freezing", "frozen" or "thawing" for good then, and systemd starts no
// stop job for it, nor thaws one that is "thawing". But it can be frozen, and thawed after
// that: without a cgroup both only set the state, at once. A unit that may still have a
// process is left alone, and so is a failed one, which stops as it is.
func unstick(ctx context.Context, c dbusConn, unit string) error {
	u, err := c.GetUnitPropertiesContext(ctx, unit)
	if err != nil || u["SubState"] != "exited" || u["FreezerState"] == "running" {
		return err
	}
	if ended, err := noProcess(ctx, c, unit); err != nil || !ended {
		return err
	}
	if u["FreezerState"] == "thawing" {
		if err := c.FreezeUnit(ctx, unit); err != nil {
			return err
		}
	}
	return c.ThawUnit(ctx, unit)
}

// tasks is the number of threads in a unit's cgroup, by its service
// properties: zombies count, which a process is while one of its threads is in
// the kernel. systemd says all ones when the unit has no cgroup any more; an
// answer without the number says nothing, not that none is left.
func tasks(p map[string]any) (uint64, error) {
	n, ok := p["TasksCurrent"].(uint64)
	if !ok {
		return 0, fmt.Errorf("systemd does not say how many tasks are left: TasksCurrent is %v", p["TasksCurrent"])
	}
	if n == math.MaxUint64 {
		return 0, nil
	}
	return n, nil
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
	if err := checkID(id); err != nil {
		return Status{}, err
	}
	unit := s.Unit(id)
	var u map[string]any
	err := s.call(ctx, func(c dbusConn) (err error) {
		u, err = c.GetUnitPropertiesContext(ctx, unit)
		return err
	})
	if err != nil {
		return Status{}, fmt.Errorf("reading %s: %w", unit, err)
	}
	if u["LoadState"] != "loaded" {
		return Status{State: Unknown}, nil
	}
	desc, _ := u["Description"].(string)
	stamp := stampOf(desc)
	switch u["ActiveState"] {
	case "active", "activating", "reloading", "deactivating":
		if u["SubState"] != "exited" {
			return Status{State: Running, Ending: u["ActiveState"] == "deactivating", Frozen: u["FreezerState"] == "frozen", Stamp: stamp}, nil
		}
	}
	p, err := s.serviceProperties(ctx, unit)
	if err != nil {
		return Status{}, fmt.Errorf("reading %s: %w", unit, err)
	}
	if n, err := tasks(p); err != nil {
		return Status{}, fmt.Errorf("reading %s: %w", unit, err)
	} else if n > 0 {
		return Status{State: Running, Ending: true, Stamp: stamp}, nil
	}
	st := Status{State: Exited, Stamp: stamp}
	switch asInt(p["ExecMainCode"]) {
	case cldKilled, cldDumped:
		st.Signal = int(asInt(p["ExecMainStatus"]))
	case cldExited:
		st.ExitCode = int(asInt(p["ExecMainStatus"]))
	}
	return st, nil
}

func (s *Systemd) serviceProperties(ctx context.Context, unit string) (p map[string]any, err error) {
	err = s.call(ctx, func(c dbusConn) (err error) {
		p, err = c.GetUnitTypePropertiesContext(ctx, unit, "Service")
		return err
	})
	return p, err
}

// List returns the loaded units that are this launcher's, with their
// stamps: their name is <Prefix><id>.service with a valid id, and they are
// in Slice.
// The slice tells them apart from another launcher's whose prefix extends
// this one's (ectobase-vm- and ectobase-vm-x-): two launchers on one
// manager whose prefixes nest need distinct slices.
func (s *Systemd) List(ctx context.Context) ([]Unit, error) {
	var units []sd.UnitStatus
	err := s.call(ctx, func(c dbusConn) (err error) {
		units, err = c.ListUnitsByPatternsContext(ctx, nil, []string{s.o.Prefix + "*.service"})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("listing units: %w", err)
	}
	var ours []Unit
	for _, u := range units {
		if u.LoadState != "loaded" {
			continue
		}
		id, ok := strings.CutPrefix(u.Name, s.o.Prefix)
		if !ok {
			continue
		}
		id, ok = strings.CutSuffix(id, ".service")
		if !ok || !unitID(id) {
			continue
		}
		p, err := s.serviceProperties(ctx, u.Name)
		if err != nil {
			if n := dbusName(err); n == errNoSuchUnit || n == errNotLoaded {
				continue // gone since the listing
			}
			return nil, fmt.Errorf("reading %s: %w", u.Name, err)
		}
		if p["Slice"] != s.o.Slice {
			continue
		}
		ours = append(ours, Unit{ID: id, Stamp: stampOf(u.Description)})
	}
	return ours, nil
}

// ours refuses a loaded unit of id that is in another slice: another
// launcher's, whose prefix nests in this one's (ectobase-vm- and
// ectobase-vm-x- both name ectobase-vm-x-a.service).
func (s *Systemd) ours(ctx context.Context, id string) error {
	unit := s.Unit(id)
	var u map[string]any
	if err := s.call(ctx, func(c dbusConn) (err error) {
		u, err = c.GetUnitPropertiesContext(ctx, unit)
		return err
	}); err != nil {
		return fmt.Errorf("reading %s: %w", unit, err)
	}
	if u["LoadState"] != "loaded" {
		return nil
	}
	p, err := s.serviceProperties(ctx, unit)
	if err != nil {
		return fmt.Errorf("reading %s: %w", unit, err)
	}
	if p["Slice"] != s.o.Slice {
		return fmt.Errorf("%s is in %v, not %s: %w", unit, p["Slice"], s.o.Slice, ErrForeign)
	}
	return nil
}

func (s *Systemd) Freeze(ctx context.Context, id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	unit := s.Unit(id)
	if err := s.call(ctx, func(c dbusConn) error { return freezer(ctx, c, unit, c.FreezeUnit) }); err != nil {
		return fmt.Errorf("freezing %s: %w", unit, err)
	}
	return nil
}

func (s *Systemd) Thaw(ctx context.Context, id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	unit := s.Unit(id)
	if err := s.call(ctx, func(c dbusConn) error { return freezer(ctx, c, unit, c.ThawUnit) }); err != nil && !errors.Is(err, errEnded) {
		return fmt.Errorf("thawing %s: %w", unit, err)
	}
	return nil
}

// UnitRef names a unit on a manager, for another process to act on it.
type UnitRef struct {
	// User: the calling user's manager, not the system's.
	User bool `json:"user,omitempty"`
	// Private: the system manager's private socket, not the D-Bus system bus.
	Private bool   `json:"private,omitempty"`
	Unit    string `json:"unit"`
}

func (s *Systemd) Ref(id string) UnitRef {
	return UnitRef{User: s.o.User, Private: s.o.Private, Unit: s.Unit(id)}
}

// connect dials the user's manager, the system manager over its private
// socket, or the system manager over the D-Bus system bus.
func connect(ctx context.Context, user, private bool) (*sd.Conn, error) {
	switch {
	case user:
		return sd.NewUserConnectionContext(ctx)
	case private:
		return sd.NewSystemdConnectionContext(ctx)
	default:
		return sd.NewSystemConnectionContext(ctx)
	}
}

// Control freezes and thaws one unit by its UnitRef: for a process other
// than the launcher's (a migration's relay).
type Control struct {
	conn dbusConn
	unit string
}

// NewControl connects to ref's manager.
func NewControl(ctx context.Context, ref UnitRef) (*Control, error) {
	conn, err := connect(context.WithoutCancel(ctx), ref.User, ref.Private)
	if err != nil {
		return nil, fmt.Errorf("connecting to systemd: %w", err)
	}
	return &Control{conn: conn, unit: ref.Unit}, nil
}

// Freeze freezes the unit; it returns once its processes are frozen.
func (c *Control) Freeze(ctx context.Context) error {
	if err := freezer(ctx, c.conn, c.unit, c.conn.FreezeUnit); err != nil {
		return fmt.Errorf("freezing %s: %w", c.unit, err)
	}
	return nil
}

// Thaw thaws the unit. That its processes end as they are thawed is no error.
func (c *Control) Thaw(ctx context.Context) error {
	if err := freezer(ctx, c.conn, c.unit, c.conn.ThawUnit); err != nil && !errors.Is(err, errEnded) {
		return fmt.Errorf("thawing %s: %w", c.unit, err)
	}
	return nil
}

// Close closes the connection.
func (c *Control) Close() { c.conn.Close() }

// deviceAllow is a DeviceAllow entry: a device path or group, and its
// access.
type deviceAllow struct{ Path, Access string }

// sandbox is the properties of sb.
func sandbox(sb *Sandbox) []sd.Property {
	b := func(name string) sd.Property { return sd.Property{Name: name, Value: godbus.MakeVariant(true)} }
	props := []sd.Property{
		b("NoNewPrivileges"),
		{Name: "ProtectSystem", Value: godbus.MakeVariant("strict")},
		{Name: "ProtectHome", Value: godbus.MakeVariant("yes")},
		b("ProtectKernelTunables"),
		b("ProtectKernelModules"),
		b("ProtectControlGroups"),
		b("RestrictSUIDSGID"),
		b("LockPersonality"),
		b("RestrictRealtime"),
		{Name: "DevicePolicy", Value: godbus.MakeVariant("closed")},
	}
	if len(sb.WritablePaths) > 0 {
		props = append(props, sd.Property{Name: "ReadWritePaths", Value: godbus.MakeVariant(sb.WritablePaths)})
	}
	devs := make([]deviceAllow, 0, len(sb.Devices))
	for _, d := range sb.Devices {
		devs = append(devs, deviceAllow{Path: d, Access: "rw"})
	}
	props = append(props, sd.Property{Name: "DeviceAllow", Value: godbus.MakeVariant(devs)})
	return props
}
