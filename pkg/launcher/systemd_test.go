// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package launcher

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// noCgroup is TasksCurrent of a unit without a cgroup.
const noCgroup = uint64(math.MaxUint64)

// fakeConn is a systemd manager that records what it was asked.
type fakeConn struct {
	started  map[string][]sd.Property
	stopped  []string
	killed   []string
	reset    []string
	unit     map[string]map[string]any
	service  map[string]map[string]any
	startErr error
	stopErr  error
	// stopHangs: no stop job ends.
	stopHangs bool
	// units is what ListUnitsByPatterns answers.
	units []sd.UnitStatus
	// disconnected: the connection is gone.
	disconnected bool
	// dropErr fails the next GetUnitProperties call with it and drops the
	// connection.
	dropErr error
	// calls counts the calls made on this connection.
	calls  int
	closed bool
	frozen []string
	thawed []string
}

func newFakeConn() *fakeConn {
	return &fakeConn{started: map[string][]sd.Property{}, unit: map[string]map[string]any{}, service: map[string]map[string]any{}}
}

func (f *fakeConn) StartTransientUnitContext(_ context.Context, name, _ string, props []sd.Property, ch chan<- string) (int, error) {
	if f.startErr != nil {
		return 0, f.startErr
	}
	f.started[name] = props
	ch <- "done"
	return 1, nil
}

func (f *fakeConn) StopUnitContext(_ context.Context, name, _ string, ch chan<- string) (int, error) {
	if f.stopErr != nil {
		return 0, f.stopErr
	}
	f.stopped = append(f.stopped, name)
	if !f.stopHangs {
		ch <- "done"
	}
	return 1, nil
}

func (f *fakeConn) KillUnitWithTarget(_ context.Context, unit string, _ sd.Who, _ int32) error {
	f.killed = append(f.killed, unit)
	return nil
}

func (f *fakeConn) ResetFailedUnitContext(_ context.Context, name string) error {
	f.reset = append(f.reset, name)
	return nil
}

func (f *fakeConn) GetUnitPropertiesContext(_ context.Context, unit string) (map[string]any, error) {
	f.calls++
	if f.closed || f.disconnected {
		return nil, godbus.ErrClosed
	}
	if f.dropErr != nil {
		err := f.dropErr
		f.dropErr = nil
		f.disconnected = true
		return nil, err
	}
	if p, ok := f.unit[unit]; ok {
		return p, nil
	}
	return map[string]any{"LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}, nil
}

func (f *fakeConn) GetUnitTypePropertiesContext(_ context.Context, unit, _ string) (map[string]any, error) {
	if p, ok := f.service[unit]; ok {
		return p, nil
	}
	return map[string]any{"TasksCurrent": noCgroup}, nil
}

func (f *fakeConn) ListUnitsByPatternsContext(context.Context, []string, []string) ([]sd.UnitStatus, error) {
	return f.units, nil
}

func (f *fakeConn) FreezeUnit(_ context.Context, unit string) error {
	f.frozen = append(f.frozen, unit)
	return nil
}

func (f *fakeConn) ThawUnit(_ context.Context, unit string) error {
	f.thawed = append(f.thawed, unit)
	return nil
}

func (f *fakeConn) Connected() bool { return !f.disconnected && !f.closed }

func (f *fakeConn) Close() { f.closed = true }

func prop(props []sd.Property, name string) any {
	for _, p := range props {
		if p.Name == name {
			return p.Value.Value()
		}
	}
	return nil
}

func TestStartSetsTheUnitProperties(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	err := s.Start(t.Context(), "m-1", Spec{
		Argv:   []string{"/bin/cloud-hypervisor", "--api-socket", "path=api.sock"},
		Dir:    "/var/lib/ectobase-ch/vm/m-1",
		Limits: Limits{MemoryMax: 320 << 20, CPUQuota: 1500 * time.Millisecond, CPUWeight: 150},
	})
	if err != nil {
		t.Fatal(err)
	}
	props, ok := f.started["ectobase-vm-m-1.service"]
	if !ok {
		t.Fatalf("started %v", f.started)
	}
	for name, want := range map[string]any{
		"Slice":              "ectobase-vms.slice",
		"RemainAfterExit":    true,
		"KillMode":           "mixed",
		"WorkingDirectory":   "/var/lib/ectobase-ch/vm/m-1",
		"MemoryMax":          uint64(320 << 20),
		"CPUQuotaPerSecUSec": uint64(1500000),
		"CPUWeight":          uint64(150),
		"TimeoutStopUSec":    uint64(10000000),
	} {
		if got := prop(props, name); got != want {
			t.Errorf("%s = %#v, want %#v", name, got, want)
		}
	}
	if prop(props, "Restart") != nil {
		t.Error("a VMM unit must not restart")
	}
}

func TestStartRefusesARelativeBinary(t *testing.T) {
	if err := newSystemd(newFakeConn(), SystemdOptions{}).Start(t.Context(), "m", Spec{Argv: []string{"cloud-hypervisor"}}); err == nil {
		t.Fatal("a relative argv[0] was accepted")
	}
}

func TestStartOfALoadedUnitIsErrExists(t *testing.T) {
	f := newFakeConn()
	f.startErr = godbus.Error{Name: errUnitExists, Body: []any{"Unit ectobase-vm-m.service was already loaded or has a fragment file."}}
	if err := newSystemd(f, SystemdOptions{}).Start(t.Context(), "m", Spec{Argv: []string{"/bin/true"}}); !errors.Is(err, ErrExists) {
		t.Fatalf("Start of a loaded unit: %v, want ErrExists", err)
	}
}

func TestStatus(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	f.unit["ectobase-vm-run.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "active", "SubState": "running"}
	f.unit["ectobase-vm-ok.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "active", "SubState": "exited"}
	f.service["ectobase-vm-ok.service"] = map[string]any{"ExecMainCode": int32(1), "ExecMainStatus": int32(0), "TasksCurrent": noCgroup}
	f.unit["ectobase-vm-err.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service["ectobase-vm-err.service"] = map[string]any{"ExecMainCode": int32(1), "ExecMainStatus": int32(3), "TasksCurrent": noCgroup}
	f.unit["ectobase-vm-sig.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service["ectobase-vm-sig.service"] = map[string]any{"ExecMainCode": int32(2), "ExecMainStatus": int32(9), "TasksCurrent": noCgroup}
	// Killed, given up by systemd, and still there: a zombie and its thread in
	// the kernel (seen on a dead krbd disk). All ones: the cgroup is gone.
	f.unit["ectobase-vm-left.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service["ectobase-vm-left.service"] = map[string]any{"ExecMainCode": int32(0), "TasksCurrent": uint64(2)}
	f.unit["ectobase-vm-reset.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "inactive", "SubState": "dead"}
	f.service["ectobase-vm-reset.service"] = map[string]any{"TasksCurrent": uint64(1)}
	f.unit["ectobase-vm-empty.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service["ectobase-vm-empty.service"] = map[string]any{"ExecMainCode": int32(2), "ExecMainStatus": int32(9), "TasksCurrent": noCgroup}
	f.unit["ectobase-vm-stopping.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "deactivating", "SubState": "final-sigkill"}
	for id, want := range map[string]Status{
		"stopping": {State: Running, Ending: true},
		"left":     {State: Running, Ending: true},
		"reset":    {State: Running, Ending: true},
		"empty":    {State: Exited, Signal: 9},
		"run":      {State: Running},
		"ok":       {State: Exited},
		"err":      {State: Exited, ExitCode: 3},
		"sig":      {State: Exited, Signal: 9},
		"none":     {State: Unknown},
	} {
		got, err := s.Status(t.Context(), id)
		if err != nil || got != want {
			t.Errorf("Status(%s) = %+v, %v; want %+v", id, got, err, want)
		}
	}
}

// TestNoNumberOfTasksIsNotNone: an answer without TasksCurrent does not read
// as an ended unit.
func TestNoNumberOfTasksIsNotNone(t *testing.T) {
	unit := "ectobase-vm-m.service"
	for _, p := range []map[string]any{nil, {"TasksCurrent": "2"}, {"TasksCurrent": nil}} {
		f := newFakeConn()
		s := newSystemd(f, SystemdOptions{})
		f.unit[unit] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
		f.service[unit] = map[string]any{"Slice": DefaultSlice, "ExecMainCode": int32(2), "ExecMainStatus": int32(9)}
		maps.Copy(f.service[unit], p)
		if st, err := s.Status(t.Context(), "m"); err == nil {
			t.Errorf("Status with %v: %+v, want an error", p, st)
		}
		if err := s.Kill(t.Context(), "m"); err == nil || len(f.reset) != 0 {
			t.Errorf("Kill with %v: %v, reset %v; want an error and no reset", p, err, f.reset)
		}
	}
}

func TestStopAndKill(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{Prefix: "p-"})
	if err := s.Kill(t.Context(), "m"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.killed, []string{"p-m.service"}) || !slices.Equal(f.stopped, []string{"p-m.service"}) || !slices.Equal(f.reset, []string{"p-m.service"}) {
		t.Fatalf("killed %v, stopped %v, reset %v", f.killed, f.stopped, f.reset)
	}
	// A frozen unit's stop job fails ("frozen"): Kill thaws it after the
	// SIGKILL, which its processes then die of.
	if !slices.Equal(f.thawed, []string{"p-m.service"}) {
		t.Fatalf("thawed %v", f.thawed)
	}
	f.stopErr = godbus.Error{Name: errNoSuchUnit}
	if err := s.Stop(t.Context(), "gone"); err != nil {
		t.Fatalf("Stop of a missing unit: %v", err)
	}
}

// TestAKilledUnitWithAThreadLeftStays: a unit whose thread outlives the
// SIGKILL is not forgotten, whether systemd gave it up already or its stop job
// still waits.
func TestAKilledUnitWithAThreadLeftStays(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{StopTimeout: 50 * time.Millisecond})
	unit := "ectobase-vm-m.service"
	f.unit[unit] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service[unit] = map[string]any{"Slice": DefaultSlice, "TasksCurrent": uint64(2)}
	for _, f.stopHangs = range []bool{false, true} {
		if err := s.Kill(t.Context(), "m"); !errors.Is(err, ErrLeft) || len(f.reset) != 0 {
			t.Errorf("Kill, its stop job hanging %v: %v, reset %v; want ErrLeft and no reset", f.stopHangs, err, f.reset)
		}
	}
	f.stopHangs = false
	f.service[unit]["TasksCurrent"] = uint64(0)
	if err := s.Kill(t.Context(), "m"); err != nil || !slices.Equal(f.reset, []string{unit}) {
		t.Errorf("Kill once the thread is gone: %v, reset %v", err, f.reset)
	}
}

func TestList(t *testing.T) {
	f := newFakeConn()
	f.units = []sd.UnitStatus{
		{Name: "ectobase-vm-a.service", LoadState: "loaded"},
		{Name: "ectobase-vm-b.service", LoadState: "loaded"},
		{Name: "ectobase-vm-gone.service", LoadState: "not-found"},
		// Another provider's, whose prefix ectobase-vm-x- nests in ours.
		{Name: "ectobase-vm-x-c.service", LoadState: "loaded"},
		// Not an id.
		{Name: "ectobase-vm-.hidden.service", LoadState: "loaded"},
	}
	for _, u := range []string{"a", "b", ".hidden"} {
		f.service["ectobase-vm-"+u+".service"] = map[string]any{"Slice": "ectobase-vms.slice"}
	}
	f.service["ectobase-vm-x-c.service"] = map[string]any{"Slice": "other.slice"}
	ids, err := newSystemd(f, SystemdOptions{}).List(t.Context())
	if err != nil || !slices.Equal(ids, []Unit{{ID: "a"}, {ID: "b"}}) {
		t.Fatalf("List = %v, %v", ids, err)
	}
}

func TestInvalidIDsAreRefused(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	ctx := t.Context()
	for _, id := range []string{"", "..", "a/b", "a b", "-x"} {
		if err := s.Start(ctx, id, Spec{Argv: []string{"/bin/true"}}); err == nil {
			t.Errorf("Start(%q) accepted", id)
		}
		if err := s.Stop(ctx, id); err == nil {
			t.Errorf("Stop(%q) accepted", id)
		}
		if err := s.Kill(ctx, id); err == nil {
			t.Errorf("Kill(%q) accepted", id)
		}
		if _, err := s.Status(ctx, id); err == nil {
			t.Errorf("Status(%q) accepted", id)
		}
	}
	if len(f.started)+len(f.stopped)+len(f.killed)+len(f.reset)+f.calls != 0 {
		t.Fatalf("an invalid id reached systemd: %+v", f)
	}
}

// redialing makes a Systemd over first whose redials hand out fresh fakes.
func redialing(first *fakeConn) (*Systemd, *[]*fakeConn) {
	s := newSystemd(first, SystemdOptions{})
	var dialed []*fakeConn
	s.dial = func(ctx context.Context) (dbusConn, error) {
		if ctx.Done() != nil {
			panic("redial with a cancellable context")
		}
		c := newFakeConn()
		dialed = append(dialed, c)
		return c, nil
	}
	return s, &dialed
}

func TestRedialsALostConnection(t *testing.T) {
	first := newFakeConn()
	first.disconnected = true
	s, dialed := redialing(first)
	if _, err := s.Status(t.Context(), "m"); err != nil {
		t.Fatal(err)
	}
	if len(*dialed) != 1 || (*dialed)[0].calls != 1 || first.calls != 0 {
		t.Fatalf("dialed %d, calls on the first %d", len(*dialed), first.calls)
	}
	if !first.closed {
		t.Error("the lost connection was not closed")
	}
}

func TestRetriesACallThatLostTheConnection(t *testing.T) {
	for _, drop := range []error{godbus.ErrClosed, io.EOF} {
		first := newFakeConn()
		first.dropErr = drop
		s, dialed := redialing(first)
		if _, err := s.Status(t.Context(), "m"); err != nil {
			t.Fatalf("%v: %v", drop, err)
		}
		if len(*dialed) != 1 || (*dialed)[0].calls != 1 {
			t.Fatalf("%v: dialed %d", drop, len(*dialed))
		}
		// The next call uses the new connection.
		if _, err := s.Status(t.Context(), "m"); err != nil || (*dialed)[0].calls != 2 || len(*dialed) != 1 {
			t.Fatalf("%v: second call: %v, dialed %d", drop, err, len(*dialed))
		}
	}
}

func TestDoesNotRedialOnAnErrorOfTheCall(t *testing.T) {
	first := newFakeConn()
	s, dialed := redialing(first)
	first.stopErr = godbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}
	if err := s.Stop(t.Context(), "m"); err == nil {
		t.Fatal("Stop succeeded")
	}
	if len(*dialed) != 0 {
		t.Fatalf("redialed on a call's own error")
	}
}

func TestNoRedialAfterClose(t *testing.T) {
	first := newFakeConn()
	s, dialed := redialing(first)
	s.Close()
	if _, err := s.Status(t.Context(), "m"); err == nil {
		t.Fatal("Status after Close succeeded")
	}
	if len(*dialed) != 0 {
		t.Fatal("redialed after Close")
	}
}

func TestRelayUnits(t *testing.T) {
	if RelayID("m-1") != "m-1:relay" {
		t.Fatalf("RelayID = %q", RelayID("m-1"))
	}
	// A relay's unit name is no machine's: ':' is in no id.
	if vmstate.ValidID(RelayID("m-1")) {
		t.Fatal("a relay id is a valid machine id")
	}
	for id, want := range map[string]string{"m-1:relay": "m-1", "m-1": "", "m-1-relay": "", ":relay": "", "..:relay": ""} {
		if got, ok := RelayOf(id); got != want || ok != (want != "") {
			t.Errorf("RelayOf(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}

	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	if err := s.Start(t.Context(), RelayID("m-1"), Spec{Argv: []string{"/bin/relay"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.started["ectobase-vm-m-1:relay.service"]; !ok {
		t.Fatalf("started %v", f.started)
	}
	if err := s.Kill(t.Context(), RelayID("m-1")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"..:relay", "m-1:other", ":relay"} {
		if err := s.Start(t.Context(), bad, Spec{Argv: []string{"/bin/relay"}}); err == nil {
			t.Errorf("Start(%q) accepted", bad)
		}
	}

	f.units = []sd.UnitStatus{
		{Name: "ectobase-vm-a.service", LoadState: "loaded"},
		{Name: "ectobase-vm-a:relay.service", LoadState: "loaded"},
		{Name: "ectobase-vm-b:other.service", LoadState: "loaded"},
	}
	for _, u := range []string{"a", "a:relay", "b:other"} {
		f.service["ectobase-vm-"+u+".service"] = map[string]any{"Slice": "ectobase-vms.slice"}
	}
	units, err := s.List(t.Context())
	ids := IDs(units)
	if err != nil || !slices.Equal(ids, []string{"a", "a:relay"}) {
		t.Fatalf("List = %v, %v", ids, err)
	}
}

// A unit of another launcher (another slice), which a nested prefix can
// make share a name with ours, is never stopped or killed.
func TestKillAndStopRefuseAUnitOfAnotherSlice(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	f.unit["ectobase-vm-x-a.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "active", "SubState": "running"}
	f.service["ectobase-vm-x-a.service"] = map[string]any{"Slice": "other.slice"}
	if err := s.Kill(t.Context(), "x-a"); !errors.Is(err, ErrForeign) {
		t.Fatalf("Kill of another slice's unit: %v, want ErrForeign", err)
	}
	if err := s.Stop(t.Context(), "x-a"); !errors.Is(err, ErrForeign) {
		t.Fatalf("Stop of another slice's unit: %v, want ErrForeign", err)
	}
	if len(f.killed)+len(f.stopped)+len(f.reset) != 0 {
		t.Fatalf("killed %v, stopped %v, reset %v", f.killed, f.stopped, f.reset)
	}
	f.service["ectobase-vm-x-a.service"] = map[string]any{"Slice": "ectobase-vms.slice", "TasksCurrent": noCgroup}
	if err := s.Kill(t.Context(), "x-a"); err != nil {
		t.Fatalf("Kill of our unit: %v", err)
	}
}

func TestFreezeAndThaw(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	if err := s.Freeze(t.Context(), "m"); err != nil {
		t.Fatal(err)
	}
	if err := s.Thaw(t.Context(), "m"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.frozen, []string{"ectobase-vm-m.service"}) || !slices.Equal(f.thawed, []string{"ectobase-vm-m.service"}) {
		t.Fatalf("frozen %v, thawed %v", f.frozen, f.thawed)
	}
	f.unit["ectobase-vm-m.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "active", "SubState": "running", "FreezerState": "frozen"}
	if st, err := s.Status(t.Context(), "m"); err != nil || st != (Status{State: Running, Frozen: true}) {
		t.Fatalf("Status of a frozen unit: %+v, %v", st, err)
	}
}

func TestStartSetsOOMScoreAdjust(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	if err := s.Start(t.Context(), "m", Spec{Argv: []string{"/bin/relay"}, OOMScoreAdjust: -1000}); err != nil {
		t.Fatal(err)
	}
	if got := prop(f.started["ectobase-vm-m.service"], "OOMScoreAdjust"); got != int32(-1000) {
		t.Fatalf("OOMScoreAdjust = %#v", got)
	}
	if err := s.Start(t.Context(), "n", Spec{Argv: []string{"/bin/vmm"}}); err != nil {
		t.Fatal(err)
	}
	if got := prop(f.started["ectobase-vm-n.service"], "OOMScoreAdjust"); got != nil {
		t.Fatalf("OOMScoreAdjust = %#v without one", got)
	}
}

func TestRef(t *testing.T) {
	s := newSystemd(newFakeConn(), SystemdOptions{User: true, Prefix: "p-"})
	if got := s.Ref("m"); got != (UnitRef{User: true, Unit: "p-m.service"}) {
		t.Fatalf("Ref = %+v", got)
	}
}

// TestTheFreezerCheckIsAUnitOfItsOwn: FreezerCheckID names a unit that is
// no machine's and no relay's; the launcher starts it and lists it, so a
// provider kills one a crash left.
func TestTheFreezerCheckIsAUnitOfItsOwn(t *testing.T) {
	if _, relay := RelayOf(FreezerCheckID); relay || vmstate.ValidID(FreezerCheckID) {
		t.Fatalf("%q is a machine's or a relay's id", FreezerCheckID)
	}
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	if err := s.Start(t.Context(), FreezerCheckID, Spec{Argv: []string{"/bin/true"}}); err != nil {
		t.Fatalf("Start(%q): %v", FreezerCheckID, err)
	}
	unit := "ectobase-vm-" + FreezerCheckID + ".service"
	f.units = []sd.UnitStatus{{Name: unit, LoadState: "loaded"}}
	f.service[unit] = map[string]any{"Slice": "ectobase-vms.slice"}
	units, err := s.List(t.Context())
	if err != nil || !slices.Equal(IDs(units), []string{FreezerCheckID}) {
		t.Fatalf("List = %v, %v", units, err)
	}
}

// A unit carries its stamp (the daemon's state directory) in its
// description; Status and List read it back.
func TestTheStamp(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	if err := s.Start(t.Context(), "m", Spec{Argv: []string{"/bin/true"}, Stamp: "/var/lib/ectobase-ch"}); err != nil {
		t.Fatal(err)
	}
	desc, _ := prop(f.started["ectobase-vm-m.service"], "Description").(string)
	if got := stampOf(desc); got != "/var/lib/ectobase-ch" {
		t.Fatalf("Description %q has the stamp %q", desc, got)
	}
	f.unit["ectobase-vm-m.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "active", "SubState": "running", "Description": desc}
	if st, err := s.Status(t.Context(), "m"); err != nil || st.Stamp != "/var/lib/ectobase-ch" {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	f.units = []sd.UnitStatus{
		{Name: "ectobase-vm-m.service", LoadState: "loaded", Description: desc},
		{Name: "ectobase-vm-old.service", LoadState: "loaded", Description: "ectobase VM old"},
	}
	for _, u := range []string{"m", "old"} {
		f.service["ectobase-vm-"+u+".service"] = map[string]any{"Slice": "ectobase-vms.slice"}
	}
	units, err := s.List(t.Context())
	if err != nil || !slices.Equal(units, []Unit{{ID: "m", Stamp: "/var/lib/ectobase-ch"}, {ID: "old"}}) {
		t.Fatalf("List = %v, %v", units, err)
	}
}

// A sandboxed unit gets systemd's sandboxing: the file system read-only but
// for its writable paths, no home, no new privileges, its devices only.
func TestStartSandboxes(t *testing.T) {
	f := newFakeConn()
	s := newSystemd(f, SystemdOptions{})
	err := s.Start(t.Context(), "m", Spec{Argv: []string{"/bin/true"}, Sandbox: &Sandbox{
		WritablePaths: []string{"/var/lib/ectobase-ch", "/srv/scratch"},
		Devices:       []string{"/dev/kvm", "/dev/net/tun", "block-*"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	props := f.started["ectobase-vm-m.service"]
	for name, want := range map[string]any{
		"NoNewPrivileges":       true,
		"ProtectSystem":         "strict",
		"ProtectHome":           "yes",
		"ProtectKernelTunables": true,
		"ProtectKernelModules":  true,
		"ProtectControlGroups":  true,
		"RestrictSUIDSGID":      true,
		"LockPersonality":       true,
		"RestrictRealtime":      true,
		"DevicePolicy":          "closed",
	} {
		if got := prop(props, name); got != want {
			t.Errorf("%s = %#v, want %#v", name, got, want)
		}
	}
	if got, _ := prop(props, "ReadWritePaths").([]string); !slices.Equal(got, []string{"/var/lib/ectobase-ch", "/srv/scratch"}) {
		t.Errorf("ReadWritePaths = %#v", prop(props, "ReadWritePaths"))
	}
	got, _ := prop(props, "DeviceAllow").([]deviceAllow)
	if !slices.Equal(got, []deviceAllow{{"/dev/kvm", "rw"}, {"/dev/net/tun", "rw"}, {"block-*", "rw"}}) {
		t.Errorf("DeviceAllow = %#v", prop(props, "DeviceAllow"))
	}
	// Without a sandbox, none of it.
	if err := s.Start(t.Context(), "plain", Spec{Argv: []string{"/bin/true"}}); err != nil {
		t.Fatal(err)
	}
	if p := prop(f.started["ectobase-vm-plain.service"], "ProtectSystem"); p != nil {
		t.Errorf("an unsandboxed unit has ProtectSystem %v", p)
	}
}

// A launcher on the private socket hands its units' refs on with it, so
// that a relay freezes its VMM over the same socket.
func TestRefCarriesThePrivateSocket(t *testing.T) {
	s := newSystemd(newFakeConn(), SystemdOptions{Private: true, Prefix: "p-"})
	ref := s.Ref("m")
	if ref != (UnitRef{Private: true, Unit: "p-m.service"}) {
		t.Fatalf("Ref = %+v", ref)
	}
	b, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `{"private":true,"unit":"p-m.service"}` {
		t.Fatalf("json = %s", got)
	}
}

// stuckConn is a manager with one unit whose processes ended while it was frozen or
// thawed, as systemd 262 behaves: a stop job ends as "frozen" until the unit's freezer
// state is "running", a "thawing" unit refuses another thaw, and without a cgroup freeze
// and thaw take effect at once.
type stuckConn struct {
	*fakeConn
	unit string
}

func newStuckConn(unit, state, cgroup string, pid uint32, tasks uint64) *stuckConn {
	f := newFakeConn()
	f.unit[unit] = map[string]any{"LoadState": "loaded", "ActiveState": "active", "SubState": "exited", "FreezerState": state}
	f.service[unit] = map[string]any{"Slice": DefaultSlice, "MainPID": pid, "ControlGroup": cgroup, "TasksCurrent": tasks}
	return &stuckConn{fakeConn: f, unit: unit}
}

func (c *stuckConn) set(state string) { c.fakeConn.unit[c.unit]["FreezerState"] = state }

func (c *stuckConn) state() any { return c.fakeConn.unit[c.unit]["FreezerState"] }

func (c *stuckConn) StopUnitContext(_ context.Context, name, _ string, ch chan<- string) (int, error) {
	if c.state() != "running" {
		ch <- "frozen"
		return 1, nil
	}
	c.stopped = append(c.stopped, name)
	delete(c.fakeConn.unit, c.unit)
	delete(c.service, c.unit)
	ch <- "done"
	return 1, nil
}

func (c *stuckConn) FreezeUnit(_ context.Context, unit string) error {
	c.frozen = append(c.frozen, unit)
	c.set("frozen")
	return nil
}

func (c *stuckConn) ThawUnit(_ context.Context, unit string) error {
	if c.state() == "thawing" {
		return godbus.Error{Name: "org.freedesktop.systemd1.UnitBusy"}
	}
	c.thawed = append(c.thawed, unit)
	c.set("running")
	return nil
}

// A unit whose processes ended while they were frozen or thawed stops, whatever its freezer
// state says, and nothing is left of it.
func TestAUnitThatEndedInTheFreezerStops(t *testing.T) {
	const unit = "ectobase-vm-m.service"
	for _, state := range []string{"thawing", "freezing", "frozen"} {
		for name, end := range map[string]func(*Systemd) error{
			"Stop": func(s *Systemd) error { return s.Stop(t.Context(), "m") },
			"Kill": func(s *Systemd) error { return s.Kill(t.Context(), "m") },
		} {
			c := newStuckConn(unit, state, "", 0, noCgroup)
			s := newSystemd(c, SystemdOptions{})
			if st, err := s.Status(t.Context(), "m"); err != nil || st.State != Exited || st.Frozen {
				t.Errorf("Status of a unit that is %s: %+v, %v; want exited", state, st, err)
			}
			if err := end(s); err != nil || !slices.Equal(c.stopped, []string{unit}) {
				t.Errorf("%s of a unit that is %s: %v, stopped %v", name, state, err, c.stopped)
			}
			if st, err := s.Status(t.Context(), "m"); err != nil || st.State != Unknown {
				t.Errorf("after %s: %+v, %v", name, st, err)
			}
		}
	}
}

// As long as systemd does not say that no process is left, a unit in that state is not
// touched, and Stop and Kill fail.
func TestAUnitInTheFreezerWithAProcessLeftDoesNotStop(t *testing.T) {
	const unit, cgroup = "ectobase-vm-m.service", "/ectobase-vms.slice/ectobase-vm-m.service"
	for name, c := range map[string]*stuckConn{
		"a cgroup with a task": newStuckConn(unit, "thawing", cgroup, 0, 1),
		"a cgroup":             newStuckConn(unit, "thawing", cgroup, 0, 0),
		"a main process":       newStuckConn(unit, "thawing", "", 4711, noCgroup),
	} {
		s := newSystemd(c, SystemdOptions{})
		if err := s.Stop(t.Context(), "m"); err == nil {
			t.Errorf("%s: Stop succeeded", name)
		}
		if err := s.Kill(t.Context(), "m"); err == nil {
			t.Errorf("%s: Kill succeeded", name)
		}
		if len(c.frozen) != 0 || len(c.stopped) != 0 || c.state() != "thawing" {
			t.Errorf("%s: frozen %v, stopped %v, state %v; want it left alone", name, c.frozen, c.stopped, c.state())
		}
	}
	// Nor is it if systemd does not answer about its processes.
	c := newStuckConn(unit, "thawing", "", 0, noCgroup)
	delete(c.service[unit], "MainPID")
	if err := newSystemd(c, SystemdOptions{}).Stop(t.Context(), "m"); err == nil {
		t.Error("Stop succeeded without a word on the main process")
	}
}

// muteConn never answers a freeze or a thaw. Its unit's processes end at once.
type muteConn struct{ *stuckConn }

func (c muteConn) FreezeUnit(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
func (c muteConn) ThawUnit(ctx context.Context, _ string) error   { <-ctx.Done(); return ctx.Err() }

// systemd never answers a freeze or a thaw during which the unit's processes end. A thaw has
// done its work then; a freeze has not.
func TestAFreezerCallEndsWithTheProcesses(t *testing.T) {
	c := muteConn{newStuckConn("ectobase-vm-m.service", "thawing", "", 0, noCgroup)}
	s, ctl := newSystemd(c, SystemdOptions{}), &Control{conn: c, unit: "ectobase-vm-m.service"}
	if err := s.Thaw(t.Context(), "m"); err != nil {
		t.Errorf("Thaw: %v", err)
	}
	if err := ctl.Thaw(t.Context()); err != nil {
		t.Errorf("Control.Thaw: %v", err)
	}
	if err := s.Freeze(t.Context(), "m"); !errors.Is(err, errEnded) {
		t.Errorf("Freeze: %v, want errEnded", err)
	}
	if err := ctl.Freeze(t.Context()); !errors.Is(err, errEnded) {
		t.Errorf("Control.Freeze: %v, want errEnded", err)
	}
	// So it is for a process that a signal ended.
	c.fakeConn.unit["ectobase-vm-m.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed", "FreezerState": "thawing"}
	if err := s.Thaw(t.Context(), "m"); err != nil {
		t.Errorf("Thaw of a killed process: %v", err)
	}
	// With a process there, only the caller's context ends the wait.
	c = muteConn{newStuckConn("ectobase-vm-m.service", "thawing", "/a", 1, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*endedPoll)
	defer cancel()
	if err := newSystemd(c, SystemdOptions{}).Thaw(ctx, "m"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Thaw with a process left: %v", err)
	}
}
