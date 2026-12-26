// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package launcher supervises the VMM processes. Each VM's VMM runs in its
// own unit, which outlives the provider: a restarted or upgraded provider
// finds its VMs by name and re-adopts them. Systemd is the only backend; a
// cgroup shim for hosts without systemd would implement the same interface.
package launcher

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// ErrExists: a unit of that id is loaded already.
var ErrExists = errors.New("launcher: the unit exists")

// ErrForeign: the unit of that name is not this launcher's (another slice):
// it is never stopped or killed.
var ErrForeign = errors.New("launcher: the unit is another launcher's")

// ErrLeft: a thread of the unit outlived its SIGKILL: it is in the kernel, as
// in a disk request that is not answered, and may still write.
var ErrLeft = errors.New("launcher: the unit has threads left in the kernel")

// State is what a unit's process is doing.
type State int

const (
	// Unknown: there is no unit of that id.
	Unknown State = iota
	// Running: the unit has a process, if only one that is ending (Ending).
	Running
	// Exited: the process ended, and no thread of the unit is left; Status
	// says how.
	Exited
)

func (s State) String() string {
	switch s {
	case Running:
		return "running"
	case Exited:
		return "exited"
	default:
		return "unknown"
	}
}

// Status is a unit's state. For Exited, ExitCode is the exit status, or
// Signal the signal that killed the process.
type Status struct {
	State    State
	ExitCode int
	Signal   int
	// Frozen: the unit's processes are frozen (Freeze).
	Frozen bool
	// Ending: the unit is being stopped, or systemd gave up on stopping it: a
	// thread of it is still in the kernel, where no signal reaches it, as in a
	// disk request that is not answered. It may still write.
	Ending bool
	// Stamp is the stamp the unit was started with (Spec.Stamp), or "".
	Stamp string
}

// Limits are a unit's resource limits; zero leaves one unset.
type Limits struct {
	// MemoryMax is the cgroup's memory.max in bytes.
	MemoryMax uint64
	// CPUQuota is the CPU time per second of wall time (1s is one CPU).
	CPUQuota time.Duration
	// CPUWeight is the cgroup's cpu.weight (1..10000).
	CPUWeight uint64
}

// Spec is the process a unit runs.
type Spec struct {
	// Argv: Argv[0] must be an absolute path.
	Argv []string
	// Dir is the working directory.
	Dir    string
	Limits Limits
	// OOMScoreAdjust, when not 0, is the process's oom_score_adj. A user
	// manager cannot lower it below its own and leaves it.
	OOMScoreAdjust int
	// Sandbox, when set, confines the unit (systemd's sandboxing).
	Sandbox *Sandbox
	// Stamp marks the unit as its starter's: the daemon's state
	// directory, which owns it. Status and List read it back. A daemon
	// kills a unit it has no record of only when the unit carries its own
	// stamp.
	Stamp string
}

// Sandbox confines a unit: the file system read-only but for
// WritablePaths (ProtectSystem=strict), no home directories, no new
// privileges, no kernel tunables, modules or cgroups, no SUID, no
// realtime; and only the Devices (paths, or systemd device groups such as
// "block-*"), read and write, besides the standard pseudo devices.
type Sandbox struct {
	WritablePaths []string
	Devices       []string
}

// Launcher starts, stops and observes the VMM units.
type Launcher interface {
	// Start starts the unit of id; ErrExists when one is loaded, running
	// or exited.
	Start(ctx context.Context, id string, spec Spec) error
	// Stop stops the unit of id (SIGTERM, then SIGKILL after a timeout)
	// and forgets it. A missing unit is no error. ErrForeign for a unit of
	// another launcher. ErrLeft, and the unit stays, when a thread of it is
	// left.
	Stop(ctx context.Context, id string) error
	// Kill kills every process of the unit of id at once and forgets it.
	// A missing unit is no error. ErrForeign for a unit of another launcher.
	// ErrLeft, and the unit stays, when a thread of it is left in the kernel.
	Kill(ctx context.Context, id string) error
	// Freeze freezes the processes of the unit of id (the cgroup freezer):
	// they stop where they are, until Thaw; SIGKILL still ends them.
	Freeze(ctx context.Context, id string) error
	// Thaw thaws the unit of id. That its processes end as they are thawed is
	// no error.
	Thaw(ctx context.Context, id string) error
	// Ref names the unit of id for another process (NewControl).
	Ref(id string) UnitRef
	// Status is the unit of id's state.
	Status(ctx context.Context, id string) (Status, error)
	// List returns the loaded units, with their stamps.
	List(ctx context.Context) ([]Unit, error)
}

// Unit is a loaded unit: its id, and the stamp it was started with.
type Unit struct {
	ID    string
	Stamp string
}

// IDs is the ids of units.
func IDs(units []Unit) []string {
	ids := make([]string, 0, len(units))
	for _, u := range units {
		ids = append(ids, u.ID)
	}
	return ids
}

// RelaySuffix ends the id of a machine's relay unit: RelayID(id) is the
// unit of id's live-migration relay. ':' is in no machine id, so a
// relay's unit is never a machine's.
const RelaySuffix = ":relay"

// RelayID is the unit id of machine id's relay.
func RelayID(id string) string { return id + RelaySuffix }

// RelayOf is the machine whose relay unit id names, if it names one.
func RelayOf(id string) (string, bool) {
	m, ok := strings.CutSuffix(id, RelaySuffix)
	if !ok || !vmstate.ValidID(m) {
		return "", false
	}
	return m, true
}

// FreezerCheckID is the unit id of a provider's freezer check (a short
// unit it freezes and thaws at startup). It starts with ':', which is in
// no machine id, and is no relay's id either.
const FreezerCheckID = ":freezer-check"
