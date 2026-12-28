// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// TestTheVMMServesOneRequestAfterTheOther: a vm.info that is sent while a vm.add-disk is
// carried out is answered after it, and says what became of it, also when the client of the
// vm.add-disk is gone. One whose client is gone before the VMM read it is never carried
// out. So the answer of a vm.info is the last word on every call before it. The runtime
// relies on it for a disk whose plug was not answered (pkg/runtime/hotplug.go).
func TestTheVMMServesOneRequestAfterTheOther(t *testing.T) {
	e := chtest.Require(t)
	dir := chtest.ShortDir(t, "chapi-")
	c := startVMM(t, e, dir)
	c.Timeout = time.Minute
	ctx := t.Context()
	disk := func(name string) chapi.DiskConfig {
		path := filepath.Join(dir, name+".raw")
		if err := os.WriteFile(path, make([]byte, 1<<20), 0o600); err != nil {
			t.Fatal(err)
		}
		return chapi.DiskConfig{ID: "vol-" + name, Path: name + ".raw", ImageType: "Raw"}
	}
	// The firmware alone: no guest is needed for the VMM to have disks.
	if err := c.Create(ctx, &chapi.VmConfig{
		Cpus:    &chapi.CpusConfig{BootVcpus: 1, MaxVcpus: 1},
		Memory:  &chapi.MemoryConfig{Size: 256 << 20, Shared: true},
		Payload: chapi.PayloadConfig{Firmware: e.Firmware},
		Serial:  &chapi.ConsoleConfig{Mode: "Off"},
		Console: &chapi.ConsoleConfig{Mode: "Off"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, chapi.StateRunning)

	type answer struct {
		info *chapi.VmInfo
		err  error
	}
	// asked sends a vm.info, and fails the test if it is answered while held.
	asked := func(held string) <-chan answer {
		t.Helper()
		ch := make(chan answer, 1)
		go func() {
			info, err := c.Info(ctx)
			ch <- answer{info, err}
		}()
		select {
		case a := <-ch:
			t.Fatalf("vm.info is answered while %s: %+v, %v", held, a.info, a.err)
		case <-time.After(time.Second):
		}
		return ch
	}
	for name, gone := range map[string]bool{"waits": false, "gone": true} {
		t.Run("a client that "+name, func(t *testing.T) {
			d, late := disk(name), disk(name+"-late")
			opening, release := chtest.HoldOpen(t, filepath.Join(dir, d.Path))
			call, leave := context.WithCancel(ctx)
			defer leave()
			added := make(chan error, 1)
			go func() { added <- c.AddDisk(call, d) }()
			select {
			case <-opening:
			case err := <-added:
				t.Fatalf("vm.add-disk ended before the disk was opened: %v", err)
			case <-time.After(20 * time.Second):
				t.Fatal("the VMM does not open the disk")
			}
			// Sent meanwhile, and given up before the VMM can read it.
			short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			if err := c.AddDisk(short, late); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a second vm.add-disk meanwhile: %v, want no answer", err)
			}
			if gone {
				leave()
				if err := <-added; !errors.Is(err, context.Canceled) {
					t.Fatalf("the vm.add-disk that was given up: %v", err)
				}
			}
			answered := asked("a vm.add-disk is carried out")
			release()
			a := <-answered
			if a.err != nil || a.info.Disk(d.ID) == nil {
				t.Fatalf("the vm.info after the vm.add-disk: %+v, %v, want the disk", a.info, a.err)
			}
			if !gone {
				if err := <-added; err != nil {
					t.Fatalf("vm.add-disk: %v", err)
				}
			}
			for range 10 {
				if info, err := c.Info(ctx); err != nil || info.Has(late.ID) {
					t.Fatalf("a call whose client was gone before it was read is carried out: %+v, %v", info, err)
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	}
}
