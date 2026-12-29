// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"path/filepath"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// The events of a VMM have times on its monitor's own clock, which starts in
// the VMM's process before its API answers. To say since when a guest stands
// still (vcpusOf), the server keeps an upper bound of that clock's origin:
//   - a VMM that answers a ping at t had started its monitor by t;
//   - an event read at t was written by t: the origin is at most t minus
//     its timestamp.
//
// The bound is in memory and per VMM process: startUnit forgets it before
// it starts a VMM, and a restarted server, which has lost it, bounds it
// again from the events when it adopts the VMs.

// clockOrigin is the upper bound of the origin of a VMM's monitor clock,
// from its events, read at read, and origin, the bound so far when known.
func clockOrigin(origin time.Time, known bool, events []chapi.Event, read time.Time) time.Time {
	var latest time.Duration
	for _, e := range events {
		latest = max(latest, e.Timestamp.Since())
	}
	if o := read.Add(-latest); !known || o.Before(origin) {
		return o
	}
	return origin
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
	delete(s.monitorEnds, id)
}

// clock is machine id's clock bound, improved by its events now.
func (s *Server) clock(id string) (time.Time, error) {
	events, err := chapi.ReadEvents(filepath.Join(s.store.Dir(id), eventsFile))
	read := time.Now()
	if err != nil {
		return time.Time{}, err
	}
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	o, known := s.clocks[id]
	s.clocks[id] = clockOrigin(o, known, events, read)
	return s.clocks[id], nil
}
