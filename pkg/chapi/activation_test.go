// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const started = `{"timestamp":{"secs":1,"nanos":0},"source":"vmm","event":"started","properties":null}`
const diskActive = `{"timestamp":{"secs":2,"nanos":33},"source":"virtio-device","event":"activated","properties":{"id":"vol-data"}}`

func writeHistory(t *testing.T, path, input string) *DeviceHistory {
	t.Helper()
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	return ReadDeviceHistory(path)
}

// A guest can activate a disk before the call that added it returns.
func TestDeviceHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	from := writeHistory(t, path, started).Position()
	h := writeHistory(t, path, started+"\n\n"+diskActive+"\n")
	if active, ok := h.Activated(from, "vol-data"); !ok || !active {
		t.Errorf("disk activation: got (%v, %v)", active, ok)
	}
	if active, ok := h.Activated(from, "if-net"); !ok || active {
		t.Errorf("a different device: got (%v, %v)", active, ok)
	}
	if active, ok := h.Activated(h.Position(), "vol-data"); !ok || active {
		t.Errorf("an earlier activation: got (%v, %v)", active, ok)
	}
}

func TestDeviceHistoryOneBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	from := writeHistory(t, path, started).Position()
	for _, event := range []string{"booting", "booted", "shutdown", "deleted", "rebooting", "rebooted", "restoring", "restored", "migration-receive-started", "migration-receive-finished"} {
		h := writeHistory(t, path, started+diskActive+`{"source":"vm","event":"`+event+`"}`)
		if active, ok := h.Activated(from, "vol-data"); active || ok {
			t.Errorf("%s left an observation from another guest", event)
		}
	}
	for _, e := range []string{
		`{"source":"vm","event":"activated","properties":{"id":"vol-data"}}`,
		`{"source":"virtio-device","event":"reset","properties":{"id":"vol-data"}}`,
		`{"source":"virtio-device","event":"activated","properties":{"id":"vol-other"}}`,
		`{"source":"other","event":"shutdown","properties":{"id":"vol-data"}}`,
	} {
		if active, ok := writeHistory(t, path, started+e).Activated(from, "vol-data"); active || !ok {
			t.Errorf("unrelated event %s: got (%v, %v)", e, active, ok)
		}
	}
	if active, ok := writeHistory(t, path, started+diskActive+started).Activated(from, "vol-data"); active || ok {
		t.Error("kept an activation across VMM restart")
	}
}

func TestDeviceHistoryLost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	before := writeHistory(t, path, started).Position()
	checkUnknown := func(h *DeviceHistory, why string) {
		t.Helper()
		if active, ok := h.Activated(before, "vol-data"); active || ok {
			t.Errorf("%s: got (%v, %v), want no evidence", why, active, ok)
		}
	}
	for why, body := range map[string]string{
		"over the limit":              started + strings.Repeat(" ", 1<<20),
		"empty":                       "",
		"half a record":               started + diskActive + "{",
		"cut through the prefix":      started[:len(started)-1],
		"invalid JSON":                started + "-",
		"other prefix":                diskActive + started,
		"not an event":                started + "{}",
		"unknown activation":          started + `{"source":"virtio-device","event":"activated","properties":null}`,
		"activation without a device": started + `{"source":"virtio-device","event":"activated","properties":{"id":""}}`,
	} {
		checkUnknown(writeHistory(t, path, body), why)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	checkUnknown(ReadDeviceHistory(path), "gone")
	checkUnknown(writeHistory(t, path, started+diskActive), "another VMM with the same first event")
	checkUnknown(ReadDeviceHistory(filepath.Dir(path)), "directory")
	if err := os.Symlink(path+".old", path+".link"); err != nil {
		t.Fatal(err)
	}
	checkUnknown(ReadDeviceHistory(path+".link"), "symlink")
}

const diskRemoved = `{"timestamp":{"secs":3,"nanos":0},"source":"vm","event":"device-removed","properties":{"id":"vol-data","bdf":"0000:00:04.0"}}`

func TestDeviceHistoryReusedSlot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	var records string
	add := func(record string) *DeviceHistory {
		t.Helper()
		records += record + "\n"
		return writeHistory(t, path, records)
	}
	first := add(started).Position()
	retiring := add(diskActive).Position()
	delayed := add(diskActive)
	if delayed.Removed(retiring, "vol-data") {
		t.Fatal("the last activation does not end a slot")
	}
	removed := add(diskRemoved)
	if !removed.Removed(retiring, "vol-data") || removed.Removed(retiring, "if-data") {
		t.Error("wrong removal")
	}
	if active, ok := removed.Activated(first, "vol-data"); active || ok {
		t.Error("kept the previous attachment's activation")
	}
	next := removed.Position()
	if active, ok := removed.Activated(next, "vol-data"); active || !ok {
		t.Errorf("new attachment inherits activation: %v, %v", active, ok)
	}
	if active, ok := add(diskActive).Activated(next, "vol-data"); !active || !ok {
		t.Errorf("new attachment never activates: %v, %v", active, ok)
	}
	if add(diskRemoved).Removed(retiring, "vol-data") {
		t.Error("a second removal makes the slot ambiguous")
	}
}

func TestDeviceHistoryLeavesBootAndMigrationAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	// An unknown form of id makes the device history uncertain. The boot
	// and migration readers only need the surrounding events.
	input := `{"source":"vm","event":"booted"}
 {"source":"virtio-device","event":"activated","properties":{"id":12}}
 {"source":"vm","event":"migration-finished"}`
	if h := writeHistory(t, path, input); h != nil {
		t.Fatal("trusted a non-string device id")
	}
	all, err := ReadAllEvents(path)
	if err != nil || len(all) != 3 || all[0].Event != "booted" || all[2].Event != "migration-finished" {
		t.Fatalf("events = %v, %v", all, err)
	}
}
