// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// The live-migration eligibility restriction (MigrationConfig.MinUptime,
// --live-migration-min-uptime): a temporary mitigation of a
// cloud-hypervisor 55 deadlock
// (https://cloud-hypervisor.ectobase.dev/operate/live-migration/#deadlock). A guest's firmware moves PCI BARs early in its
// boot; a vCPU doing so holds the device's lock and waits for the VMM's
// device_tree, which a running migration's dirty-log collection holds while
// it waits for that device's lock. Migrate refuses a new attempt while the
// guest has run less than MinUptime since its latest start: a transient
// FAILED_PRECONDITION that the computelet retries.
//
// The guest's uptime comes from the VMM's event monitor: its latest start
// event (vm.boot, a reboot, a restore, or a received migration), on the
// monitor's clock, which starts in the VMM's process before its API
// answers. The server bounds that clock's origin from above, on its own
// monotonic clock (the same host clock), so the uptime it computes is a
// lower bound:
//   - a VMM that answers a ping at t had started its monitor by t;
//   - an event read at t was written by t: the origin is at most t minus
//     its timestamp.
//
// The bound is in memory and per VMM process: startUnit forgets it before
// it starts a VMM, and a restarted server, which has lost it, bounds it
// again from the events when it adopts the VMs, and at Migrate. Losing it
// restarts the window conservatively: from the latest event the VMM wrote.

// startedEvents mark a guest that started running from its beginning: its
// firmware runs anew (or it arrived by a live migration, whose source this
// restriction held too). startingEvents mark a start in progress.
var (
	startedEvents  = []string{"booted", "rebooted", "restored", chapi.EventMigrationReceiveFinished}
	startingEvents = []string{"booting", "rebooting", "restoring"}
)

// guestUptime is a lower bound of how long the guest has run since its
// latest start, at now, from its VMM's events, read at read, and origin,
// an upper bound of the VMM's monitor clock's origin when known. It also
// returns the origin bound, improved by the events. A start in progress is
// uptime 0. Without a start event, the latest event counts as the start.
func guestUptime(origin time.Time, known bool, events []chapi.Event, read, now time.Time) (time.Duration, time.Time) {
	var latest time.Duration
	start, starting := time.Duration(-1), false
	for _, e := range events {
		ts := e.Timestamp.Since()
		latest = max(latest, ts)
		switch {
		case slices.Contains(startedEvents, e.Event):
			start, starting = ts, false
		case slices.Contains(startingEvents, e.Event):
			start, starting = ts, true
		}
	}
	if o := read.Add(-latest); !known || o.Before(origin) {
		origin = o
	}
	if starting {
		return 0, origin
	}
	if start < 0 {
		start = latest
	}
	return max(now.Sub(origin.Add(start)), 0), origin
}

// boundClock records at as an upper bound of machine id's VMM monitor
// clock's origin, if it is lower than the one known.
func (s *Server) boundClock(id string, at time.Time) {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	if o, ok := s.clocks[id]; !ok || at.Before(o) {
		s.clocks[id] = at
	}
}

// forgetClock forgets machine id's clock bound: its VMM is replaced or
// gone.
func (s *Server) forgetClock(id string) {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	delete(s.clocks, id)
}

// uptime is a lower bound of machine id's guest's time since its latest
// start (guestUptime), from the events now; it improves the clock bound.
func (s *Server) uptime(id string) (time.Duration, error) {
	events, err := chapi.ReadEvents(filepath.Join(s.store.Dir(id), eventsFile))
	read := time.Now()
	if err != nil {
		return 0, err
	}
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	o, known := s.clocks[id]
	up, o := guestUptime(o, known, events, read, time.Now())
	s.clocks[id] = o
	return up, nil
}

// checkUptime refuses a new live migration of machine id while its guest
// has run less than MinUptime since its latest start: FAILED_PRECONDITION,
// transient, with the time left.
func (s *Server) checkUptime(id string) error {
	if s.cfg.Migration == nil || s.cfg.Migration.MinUptime <= 0 {
		return nil
	}
	minUp := s.cfg.Migration.MinUptime
	up, err := s.uptime(id)
	if err != nil {
		return unavailable("machine %s: %v", id, err)
	}
	if up >= minUp {
		return nil
	}
	return failedPrecondition("machine %s is not yet eligible for live migration: its guest has run %v since its latest boot, "+
		"less than --live-migration-min-uptime %v (a mitigation of a cloud-hypervisor deadlock during the guest's early boot, https://cloud-hypervisor.ectobase.dev/operate/live-migration/#deadlock); retry in %v",
		id, up.Round(time.Millisecond), minUp, (minUp - up).Round(time.Millisecond))
}
