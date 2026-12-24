// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

// The events of the event monitor (--event-monitor path=FILE) the provider
// reads. The VMM truncates the file when it starts.
const (
	EventMigrationFinished        = "migration-finished"
	EventMigrationFailed          = "migration-failed"
	EventMigrationCancelled       = "migration-cancelled"
	EventMigrationReceiveFinished = "migration-receive-finished"
	EventMigrationReceiveFailed   = "migration-receive-failed"

	// The vCPUs: a pause and a resume each write one event as they start and
	// one once they are done. A pause that failed leaves "pausing" the last.
	EventPausing  = "pausing"
	EventPaused   = "paused"
	EventResuming = "resuming"
	EventResumed  = "resumed"
)

// Event is one event monitor record.
type Event struct {
	Timestamp Timestamp `json:"timestamp"`
	Source    string    `json:"source"`
	Event     string    `json:"event"`
}

// Timestamp is an event's time on the VMM's event-monitor clock: the time
// since the monitor started, early in the VMM's process, before its API
// answers. It is Rust's Instant: the host's CLOCK_MONOTONIC, as Go's
// monotonic clock.
type Timestamp struct {
	Secs  uint64 `json:"secs"`
	Nanos uint32 `json:"nanos"`
}

// Since is the time since the monitor started.
func (t Timestamp) Since() time.Duration {
	return time.Duration(t.Secs)*time.Second + time.Duration(t.Nanos)
}

// ReadEvents reads the event monitor file at path: a stream of JSON
// objects. A record cut off at the end (still being written) is left out.
// A missing file has no events.
func ReadEvents(path string) ([]Event, error) {
	events, err := ReadAllEvents(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, io.ErrUnexpectedEOF) {
		return events, nil
	}
	return events, err
}

// ReadAllEvents is ReadEvents for a caller that concludes something from an
// event that is not there: a missing file and a record cut off at the end are
// errors too, the latter with the events before it.
func ReadAllEvents(path string) ([]Event, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var out []Event
	for {
		var e Event
		err := dec.Decode(&e)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, e)
	}
}

// LastOf returns the last of names among events[from:], or "".
func LastOf(events []Event, from int, names ...string) string {
	last := ""
	for i := max(from, 0); i < len(events); i++ {
		for _, n := range names {
			if events[i].Event == n {
				last = n
			}
		}
	}
	return last
}
