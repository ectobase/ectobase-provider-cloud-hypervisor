// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// startVMM runs cloud-hypervisor in dir (its working directory, so the
// relative paths of the config resolve there) and returns a client.
func startVMM(t *testing.T, e chtest.Env, dir string) *chapi.Client {
	t.Helper()
	cmd := exec.Command(e.CloudHypervisor, "--api-socket", "path=api.sock", "--event-monitor", "path=events.json", "--guest-shutdown-action", "shutdown-vm")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	c := chapi.New(filepath.Join(dir, "api.sock"))
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := c.Ping(t.Context()); err == nil {
			return c
		} else if time.Now().After(deadline) {
			t.Fatalf("vmm.ping: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitState polls vm.info until the VM is in state.
func waitState(t *testing.T, c *chapi.Client, state string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		info, err := c.Info(t.Context())
		if err == nil && info.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("VM did not reach %s: %+v, %v", state, info, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAgainstCloudHypervisor(t *testing.T) {
	e := chtest.Require(t)
	dir := chtest.ShortDir(t, "chapi-")
	chtest.CopyGuest(t, e, filepath.Join(dir, "boot.raw"))
	if err := os.WriteFile(filepath.Join(dir, "data.raw"), make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	c := startVMM(t, e, dir)
	ctx := t.Context()

	if _, err := c.Info(ctx); !errors.Is(err, chapi.ErrNotCreated) {
		t.Fatalf("Info before Create: %v, want ErrNotCreated", err)
	}
	cfg := &chapi.VmConfig{
		Cpus:    &chapi.CpusConfig{BootVcpus: 1, MaxVcpus: 1},
		Memory:  &chapi.MemoryConfig{Size: 256 << 20, Shared: true},
		Payload: chapi.PayloadConfig{Firmware: e.Firmware},
		Disks:   []chapi.DiskConfig{{ID: "vol-boot", Path: "boot.raw", ImageType: "Raw"}},
		Serial:  &chapi.ConsoleConfig{Mode: "Socket", Socket: "serial.sock"},
		Console: &chapi.ConsoleConfig{Mode: "Off"},
	}
	if err := c.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, chapi.StateCreated)
	// Cold-plugged while Created, present after boot.
	if err := c.AddDisk(ctx, chapi.DiskConfig{ID: "vol-data", Path: "data.raw", ImageType: "Raw"}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddDisk(ctx, chapi.DiskConfig{ID: "vol-data", Path: "data.raw", ImageType: "Raw"}); !errors.Is(err, chapi.ErrDuplicateID) {
		t.Fatalf("second AddDisk: %v, want ErrDuplicateID", err)
	}
	serial := chtest.DialSerial(t, filepath.Join(dir, "serial.sock"))
	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, chapi.StateRunning)
	serial.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	serial.Send(t, "ls /sys/block")
	serial.WaitFor(t, "vdb", 10*time.Second)

	if err := c.RemoveDevice(ctx, "nope"); !errors.Is(err, chapi.ErrNoDevice) {
		t.Fatalf("RemoveDevice of an unknown id: %v, want ErrNoDevice", err)
	}
	if err := c.RemoveDevice(ctx, "vol-data"); err != nil {
		t.Fatal(err)
	}
	// The config drops the device at once; the device tree once the guest
	// ejected it.
	if info, err := c.Info(ctx); err != nil || info.Disk("vol-data") != nil {
		t.Fatalf("the config after RemoveDevice: %+v, %v", info, err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		info, err := c.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !info.Has("vol-data") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the guest did not eject vol-data: %+v", info.DeviceTree)
		}
		time.Sleep(200 * time.Millisecond)
	}
	serial.Send(t, "ls /sys/block; echo EJECTED-$((1))")
	if out := serial.WaitFor(t, "EJECTED-1\r", 10*time.Second); strings.Contains(out[strings.LastIndex(out, "EJECTED-$((1))"):], "vdb") {
		t.Fatalf("the guest still has vdb once the device tree dropped it:\n%s", out)
	}

	if err := c.PowerButton(ctx); err != nil {
		t.Fatal(err)
	}
	serial.WaitFor(t, "ECTOBASE-POWEROFF", 30*time.Second)
	waitState(t, c, chapi.StateCreated)
	var apiErr *chapi.APIError
	if err := c.Shutdown(ctx); !errors.As(err, &apiErr) || apiErr.Status != 500 {
		t.Fatalf("Shutdown of a VM that is not running: %v, want HTTP 500", err)
	}
	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, chapi.StateRunning)
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, chapi.StateCreated)
	if err := c.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); !errors.Is(err, chapi.ErrNotCreated) {
		t.Fatalf("Info after Delete: %v, want ErrNotCreated", err)
	}
	if err := c.ShutdownVMM(ctx); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for cctx.Err() == nil {
		if _, err := c.Ping(cctx); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the VMM still answers after vmm.shutdown")
}
