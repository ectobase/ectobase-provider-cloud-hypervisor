// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"

	"golang.org/x/sys/unix"
)

// startVMM runs cloud-hypervisor in dir (its working directory, so the
// relative paths of the config resolve there) and returns a client. Its log goes
// to vmm.log there, and its process id to vmm.pid.
func startVMM(t *testing.T, e chtest.Env, dir string) *chapi.Client {
	t.Helper()
	cmd := exec.Command(e.CloudHypervisor, "--api-socket", "path=api.sock", "--event-monitor", "path=events.json", "--guest-shutdown-action", "shutdown-vm")
	cmd.Dir = dir
	log, err := os.Create(filepath.Join(dir, "vmm.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if err := os.WriteFile(filepath.Join(dir, "vmm.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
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

// TestABootThatFailedAtALock: what vm.boot leaves when it fails after the
// VM was made, as on a disk that is locked: a VM that is "Created", has never
// run, and that no vm.boot starts any more, the lock gone or not. A vm.shutdown
// clears it. The runtime relies on all of it (pkg/runtime/boot.go).
func TestABootThatFailedAtALock(t *testing.T) {
	e := chtest.Require(t)
	dir := chtest.ShortDir(t, "chapi-")
	disk := filepath.Join(dir, "boot.raw")
	chtest.CopyGuest(t, e, disk)
	c := startVMM(t, e, dir)
	ctx := t.Context()
	if err := c.Create(ctx, &chapi.VmConfig{
		Cpus:    &chapi.CpusConfig{BootVcpus: 1, MaxVcpus: 1},
		Memory:  &chapi.MemoryConfig{Size: 256 << 20, Shared: true},
		Payload: chapi.PayloadConfig{Firmware: e.Firmware},
		Disks:   []chapi.DiskConfig{{ID: "vol-boot", Path: "boot.raw", ImageType: "Raw"}},
		Serial:  &chapi.ConsoleConfig{Mode: "Off"},
		Console: &chapi.ConsoleConfig{Mode: "Off"},
	}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(disk, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		t.Fatal(err)
	}
	var apiErr *chapi.APIError
	if err := c.Boot(ctx); !errors.As(err, &apiErr) || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("vm.boot with the disk locked: %v, want a refusal that names the lock", err)
	}
	_ = f.Close()
	if err := c.Boot(ctx); !errors.As(err, &apiErr) || !strings.Contains(err.Error(), "already created") {
		t.Fatalf("vm.boot with the lock gone: %v, want \"already created\"", err)
	}
	if info, err := c.Info(ctx); err != nil || info.State != chapi.StateCreated {
		t.Fatalf("vm.info: %+v, %v, want Created", info, err)
	}
	events := func() string {
		t.Helper()
		// The monitor writes them after the call was answered.
		time.Sleep(200 * time.Millisecond)
		ev, err := chapi.ReadAllEvents(filepath.Join(dir, "events.json"))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range ev {
			names = append(names, e.Event)
		}
		return strings.Join(names, " ")
	}
	if got := events(); got != "starting started booting" {
		t.Errorf("the events of a guest that never ran: %q", got)
	}
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	// What the runtime sends too when the vm.boot failed before there was a VM.
	if err := c.Shutdown(ctx); !errors.As(err, &apiErr) {
		t.Errorf("vm.shutdown without a VM: %v, want a refusal", err)
	}
	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, chapi.StateRunning)
	if got := events(); !strings.HasPrefix(got, "starting started booting shutdown booting booted") {
		t.Errorf("the events of the guest that runs: %q", got)
	}
}
