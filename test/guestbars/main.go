// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command guestbars moves the addresses of all virtio devices of the test guest
// (nix/test-guest.nix, as /ectobase-bars) for as long as it runs, for TestMoveWhileABarMoves
// (pkg/chapi). It takes the devices from their driver, and then adds 8 GiB to the 64-bit BAR 0
// of each and takes them off again. It leaves out a device that is gone.
//
// It writes how many rounds it has made to /tmp/rounds.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// upper is where the upper half of BAR 0 is in the config space. A write of it moves the BAR.
const upper = 0x14

type device struct {
	config *os.File
	bar    uint32
}

func open(dir string) (*device, error) {
	if err := os.WriteFile(filepath.Join(dir, "driver", "unbind"), []byte(filepath.Base(dir)), 0); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "config"), os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	var b [4]byte
	if _, err := f.ReadAt(b[:], upper); err != nil {
		return nil, err
	}
	return &device{config: f, bar: binary.LittleEndian.Uint32(b[:])}, nil
}

// run ends only with an error.
func run() error {
	dirs, err := filepath.Glob("/sys/bus/pci/devices/*")
	if err != nil {
		return err
	}
	var devices []*device
	for _, dir := range dirs {
		if v, err := os.ReadFile(filepath.Join(dir, "vendor")); err != nil || strings.TrimSpace(string(v)) != "0x1af4" {
			continue
		}
		d, err := open(dir)
		if err != nil {
			return err
		}
		devices = append(devices, d)
	}
	fmt.Println("ECTOBASE-BARS", len(devices))
	var told time.Time
	for n := 1; ; n++ {
		for _, add := range []uint32{2, 0} {
			for i, d := range devices {
				if d == nil {
					continue
				}
				if _, err := d.config.WriteAt(binary.LittleEndian.AppendUint32(nil, d.bar+add), upper); err != nil {
					_ = d.config.Close()
					devices[i] = nil
				}
			}
		}
		if time.Since(told) > 50*time.Millisecond {
			told = time.Now()
			// By a rename, so that no reader finds it empty.
			if err := os.WriteFile("/tmp/rounds.new", []byte(strconv.Itoa(n)), 0o600); err != nil {
				return err
			}
			if err := os.Rename("/tmp/rounds.new", "/tmp/rounds"); err != nil {
				return err
			}
		}
	}
}

func main() {
	fmt.Println("ECTOBASE-BARS-ERROR", run())
	os.Exit(1)
}
