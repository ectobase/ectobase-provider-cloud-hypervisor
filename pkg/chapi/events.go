// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// The events of the event monitor (--event-monitor path=FILE) the provider
// reads. The VMM truncates the file when it starts.
const (
	EventMigrationFinished        = "migration-finished"
	EventMigrationFailed          = "migration-failed"
	EventMigrationCancelled       = "migration-cancelled"
	EventMigrationReceiveFinished = "migration-receive-finished"
	EventMigrationReceiveFailed   = "migration-receive-failed"
)

// Event is one event monitor record.
type Event struct {
	Source string `json:"source"`
	Event  string `json:"event"`
}

// ReadEvents reads the event monitor file at path: a stream of JSON
// objects. A record cut off at the end (still being written) is left out.
// A missing file has no events.
func ReadEvents(path string) ([]Event, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var out []Event
	for {
		var e Event
		err := dec.Decode(&e)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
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
