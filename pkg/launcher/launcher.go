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

// State is what a unit's process is doing.
type State int

const (
	// Unknown: there is no unit of that id.
	Unknown State = iota
	// Running: the process runs.
	Running
	// Exited: the process ended; Status says how.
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
}

// Launcher starts, stops and observes the VMM units.
type Launcher interface {
	// Start starts the unit of id; ErrExists when one is loaded, running
	// or exited.
	Start(ctx context.Context, id string, spec Spec) error
	// Stop stops the unit of id (SIGTERM, then SIGKILL after a timeout)
	// and forgets it. A missing unit is no error.
	Stop(ctx context.Context, id string) error
	// Kill kills every process of the unit of id at once and forgets it.
	// A missing unit is no error.
	Kill(ctx context.Context, id string) error
	// Status is the unit of id's state.
	Status(ctx context.Context, id string) (Status, error)
	// List returns the ids of the loaded units.
	List(ctx context.Context) ([]string, error)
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
