// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// EventPosition marks the end of the monitor history before a hot plug.
type EventPosition struct {
	Device uint64            `json:"device"`
	Inode  uint64            `json:"inode"`
	Bytes  int               `json:"bytes"`
	Prefix [sha256.Size]byte `json:"prefix"`
}

// DeviceHistory is one reading of the VMM's event monitor for all its
// devices. An unreadable history cannot say that an event is missing.
type DeviceHistory struct {
	device, inode uint64
	data          []byte
	events        []deviceEvent
	boots         int
}

type deviceEvent struct {
	Source     string `json:"source"`
	Event      string `json:"event"`
	Properties struct {
		ID string `json:"id"`
	} `json:"properties"`
	end int
}

// IsBoot identifies a completed boot in the VMM's event monitor.
func IsBoot(source, event string) bool { return source == "vm" && event == "booted" }

func (e deviceEvent) activation() bool { return e.Source == "virtio-device" && e.Event == "activated" }
func (e deviceEvent) removal() bool    { return e.Source == "vm" && e.Event == "device-removed" }

// A guest restart can keep the VMM and the event file. Devices now in
// its boot configuration no longer count as additions to a running guest.
func (e deviceEvent) changesGuest() bool {
	switch e.Source {
	case "vmm":
		return e.Event == "starting" || e.Event == "started" || e.Event == "shutdown"
	case "vm":
		switch e.Event {
		case "booting", "booted", "shutdown", "deleted", "rebooting", "rebooted", "restoring", "restored",
			"migration-receive-starting", "migration-receive-started", EventMigrationReceiveFinished:
			return true
		}
	}
	return false
}

// ReadDeviceHistory returns nil for an incomplete history. The caller
// can ask even a nil history about a device and gets no evidence.
func ReadDeviceHistory(path string) *DeviceHistory {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	// Bound the work on a VM whose event log has grown large. A partial
	// interval cannot establish the absence of an activation.
	const limit = 1 << 20
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size <= 0 || st.Size > limit {
		return nil
	}
	data := make([]byte, st.Size)
	_, err = io.ReadFull(f, data)
	if err != nil {
		return nil
	}
	h := &DeviceHistory{device: st.Dev, inode: st.Ino, data: data}
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var e deviceEvent
		err = dec.Decode(&e)
		if err == io.EOF && len(h.events) != 0 {
			return h
		}
		if err != nil || e.Source == "" || e.Event == "" {
			return nil
		}
		if (e.activation() || e.removal()) && e.Properties.ID == "" {
			return nil
		}
		if IsBoot(e.Source, e.Event) {
			h.boots++
		}
		e.end = int(dec.InputOffset())
		h.events = append(h.events, e)
	}
}

// Boots counts the completed boots already in the monitor.
func (h *DeviceHistory) Boots() int { return h.boots }

// Position is kept across a restart of the machine runtime.
func (h *DeviceHistory) Position() EventPosition {
	if h == nil {
		return EventPosition{}
	}
	return EventPosition{Device: h.device, Inode: h.inode, Bytes: len(h.data), Prefix: sha256.Sum256(h.data)}
}

// Activated tells whether a guest driver activated id since from, and
// whether the history lets us say so.
func (h *DeviceHistory) Activated(from EventPosition, id string) (active, known bool) {
	s := h.activity(from, id)
	return s == activated, s == activated || s == waiting
}

// Removed asks whether the last occupant of id has left. An old activation
// can be queued when the VMM first says the device has gone.
func (h *DeviceHistory) Removed(from EventPosition, id string) bool {
	return h.activity(from, id) == removed
}

type activity uint8

const (
	unknownActivity activity = iota
	waiting
	activated
	removed
)

// Includes checks that the VMM still has every byte up to a known
// position in the same monitor file.
func (h *DeviceHistory) Includes(from EventPosition) bool {
	return h != nil && h.device == from.Device && h.inode == from.Inode &&
		from.Bytes > 0 && from.Bytes <= len(h.data) && sha256.Sum256(h.data[:from.Bytes]) == from.Prefix
}

func (h *DeviceHistory) activity(from EventPosition, id string) activity {
	if id == "" || !h.Includes(from) {
		return unknownActivity
	}
	state := waiting
	for _, e := range h.events {
		if e.end <= from.Bytes {
			continue
		}
		if e.changesGuest() {
			return unknownActivity
		}
		if e.Properties.ID != id {
			continue
		}
		switch {
		case e.removal():
			if state == removed {
				return unknownActivity
			}
			state = removed
		case e.activation():
			if state == removed {
				return unknownActivity
			}
			state = activated
		}
	}
	return state
}
