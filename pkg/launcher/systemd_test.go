// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package launcher

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
)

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
	ch <- "done"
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
	if p, ok := f.unit[unit]; ok {
		return p, nil
	}
	return map[string]any{"LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}, nil
}

func (f *fakeConn) GetUnitTypePropertiesContext(_ context.Context, unit, _ string) (map[string]any, error) {
	return f.service[unit], nil
}

func (f *fakeConn) ListUnitsByPatternsContext(context.Context, []string, []string) ([]sd.UnitStatus, error) {
	return []sd.UnitStatus{
		{Name: "ectobase-vm-a.service", LoadState: "loaded"},
		{Name: "ectobase-vm-b.service", LoadState: "loaded"},
		{Name: "ectobase-vm-gone.service", LoadState: "not-found"},
	}, nil
}

func (f *fakeConn) Close() {}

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
	f.service["ectobase-vm-ok.service"] = map[string]any{"ExecMainCode": int32(1), "ExecMainStatus": int32(0)}
	f.unit["ectobase-vm-err.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service["ectobase-vm-err.service"] = map[string]any{"ExecMainCode": int32(1), "ExecMainStatus": int32(3)}
	f.unit["ectobase-vm-sig.service"] = map[string]any{"LoadState": "loaded", "ActiveState": "failed", "SubState": "failed"}
	f.service["ectobase-vm-sig.service"] = map[string]any{"ExecMainCode": int32(2), "ExecMainStatus": int32(9)}
	for id, want := range map[string]Status{
		"run":  {State: Running},
		"ok":   {State: Exited},
		"err":  {State: Exited, ExitCode: 3},
		"sig":  {State: Exited, Signal: 9},
		"none": {State: Unknown},
	} {
		got, err := s.Status(t.Context(), id)
		if err != nil || got != want {
			t.Errorf("Status(%s) = %+v, %v; want %+v", id, got, err, want)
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
	f.stopErr = godbus.Error{Name: errNoSuchUnit}
	if err := s.Stop(t.Context(), "gone"); err != nil {
		t.Fatalf("Stop of a missing unit: %v", err)
	}
}

func TestList(t *testing.T) {
	ids, err := newSystemd(newFakeConn(), SystemdOptions{}).List(t.Context())
	if err != nil || !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("List = %v, %v", ids, err)
	}
}
