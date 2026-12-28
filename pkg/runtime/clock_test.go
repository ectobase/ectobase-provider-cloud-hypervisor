// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// ev is an event at ms milliseconds on the VMM's monitor clock.
func ev(name string, ms int) chapi.Event {
	d := time.Duration(ms) * time.Millisecond
	return chapi.Event{Source: "vm", Event: name, Timestamp: chapi.Timestamp{Secs: uint64(d / time.Second), Nanos: uint32(d % time.Second)}}
}

// TestClockOrigin checks the bound of the monitor clock's origin: from the
// server's own observations, and from the events it read.
func TestClockOrigin(t *testing.T) {
	t0 := time.Now()
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	boot := []chapi.Event{ev("starting", 0), ev("started", 1), ev("booting", 300), ev("booted", 310), ev("activated", 500)}
	for _, tt := range []struct {
		name   string
		origin time.Time
		known  bool
		events []chapi.Event
		read   time.Time
		want   time.Time
	}{
		// The VMM answered a ping at 50 ms: its monitor started by then.
		{name: "a ping", origin: at(50), known: true, events: boot, read: at(2000), want: at(50)},
		// A restarted server knows no origin: the latest event bounds it.
		{name: "the bound lost", events: boot, read: at(60000), want: at(60000 - 500)},
		// An event read earlier than the known bound allows improves it.
		{name: "the events improve the bound", origin: at(400), known: true, events: boot, read: at(600), want: at(100)},
		{name: "no events", read: at(1000), want: at(1000)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := clockOrigin(tt.origin, tt.known, tt.events, tt.read); !got.Equal(tt.want) {
				t.Fatalf("clockOrigin: %v, want %v", got.Sub(t0), tt.want.Sub(t0))
			}
		})
	}
}
