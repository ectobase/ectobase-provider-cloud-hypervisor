// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// events is what cloud-hypervisor v55 writes: pretty-printed objects
// separated by blank lines, the last one cut off mid-write.
const events = `{
  "timestamp": {
    "secs": 0,
    "nanos": 30330
  },
  "source": "vmm",
  "event": "starting",
  "properties": null
}

{
  "timestamp": {
    "secs": 3,
    "nanos": 1
  },
  "source": "vm",
  "event": "migration-failed",
  "properties": null
}

{
  "timestamp": {
    "secs": 5,
    "nanos": 1
  },
  "source": "vm",
  "event": "migration-finished",
  "properties": null
}

{
  "timestamp": {
    "secs": 5,`

func TestReadEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	if got, err := ReadEvents(path); err != nil || got != nil {
		t.Fatalf("ReadEvents of no file = %v, %v", got, err)
	}
	if _, err := ReadAllEvents(path); err == nil {
		t.Fatal("ReadAllEvents of no file: no error")
	}
	if err := os.WriteFile(path, []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadEvents(path)
	if err != nil || len(got) != 3 || got[0].Event != "starting" || got[2].Source != "vm" {
		t.Fatalf("ReadEvents = %+v, %v", got, err)
	}
	if got, err := ReadAllEvents(path); err == nil || len(got) != 3 {
		t.Fatalf("ReadAllEvents with a record cut off = %+v, %v; want the 3 before it and an error", got, err)
	}
	if err := os.WriteFile(path, []byte(events[:strings.LastIndex(events, "{\n  \"timestamp\"")]), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAllEvents(path); err != nil || len(got) != 3 {
		t.Fatalf("ReadAllEvents = %+v, %v", got, err)
	}
	terminal := []string{EventMigrationFinished, EventMigrationFailed, EventMigrationCancelled}
	if last := LastOf(got, 0, terminal...); last != EventMigrationFinished {
		t.Fatalf("LastOf from 0 = %q", last)
	}
	if last := LastOf(got, 3, terminal...); last != "" {
		t.Fatalf("LastOf past the end = %q", last)
	}
	if last := LastOf(got, 1, EventMigrationFailed); last != EventMigrationFailed {
		t.Fatalf("LastOf(failed) = %q", last)
	}
}
