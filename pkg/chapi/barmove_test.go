// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

const (
	// envBarMoves is how many VMs each row of TestMoveWhileABarMoves moves, instead of a few.
	envBarMoves = "ECTOBASE_CH_BAR_MOVES"
	// moveLimit is how long a move may take. It takes less than a second.
	moveLimit = 30 * time.Second
)

// TestMoveWhileABarMoves moves VMs whose firmware or guest moves the address of a PCI device (a
// BAR) meanwhile. Without our patch (nix/patches) such a move can hang for good, and the guest
// with it (cloud-hypervisor#9463); in the rows with the loop it nearly always does. docs/contribute.md
// says how to move more of them, as for the numbers in docs/operate/live-migration.md.
func TestMoveWhileABarMoves(t *testing.T) {
	e := chtest.Require(t)
	rows := []*barRow{
		// The firmware places the devices about 300 ms after the start.
		{name: "firmware", moves: 4, after: 170 * time.Millisecond, spread: 180 * time.Millisecond},
		{name: "0.5s", moves: 1, after: 500 * time.Millisecond},
		{name: "1s", moves: 1, after: time.Second},
		{name: "loop", moves: 2, after: 10 * time.Second, loop: true},
		{name: "loop and detach", moves: 2, after: 10 * time.Second, loop: true, detach: true},
	}
	t.Cleanup(func() {
		for _, r := range rows {
			t.Logf("%-16s %d moves: %d hung, %d failed otherwise", r.name, r.done, r.hung, r.failed)
		}
	})
	for _, r := range rows {
		if v := os.Getenv(envBarMoves); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				t.Fatalf("%s: %v", envBarMoves, err)
			}
			r.moves = n
		}
		for i := range r.moves {
			t.Run(fmt.Sprintf("%s/%d", r.name, i), func(t *testing.T) {
				t.Parallel()
				hung := false
				defer func() { r.count(t.Failed(), hung) }()
				r.move(t, e, i, &hung)
			})
		}
	}
}

// barRow is one way to move a VM.
type barRow struct {
	name  string
	moves int
	// after is when a move starts, from the start of the guest; the moves of a row are spread
	// evenly over spread.
	after, spread time.Duration
	// loop: the guest moves the addresses of its virtio devices all the time (test/guestbars).
	loop bool
	// detach: a disk is detached just before the move, and most guests give it up during the move.
	// Before that the VMM is asked many times to remove its random device. It refuses that only
	// after it took the locks that it takes to remove a disk.
	detach bool

	mu                 sync.Mutex
	done, hung, failed int
}

func (r *barRow) count(failed, hung bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done++
	switch {
	case hung:
		r.hung++
	case failed:
		r.failed++
	}
}

// move boots a VM and moves it. It sets hung if a call or the move does not end.
func (r *barRow) move(t *testing.T, e chtest.Env, i int, hung *bool) {
	ctx := t.Context()
	from, to := chtest.ShortDir(t, "bar-"), chtest.ShortDir(t, "bar-")
	data := filepath.Join(from, "data.raw")
	if err := os.WriteFile(data, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	source, target := startVMM(t, e, from), startVMM(t, e, to)
	stuck := func(what string, err error) {
		t.Helper()
		*hung = true
		t.Fatalf("%s did not end: %v\nthe source:\n%s", what, err, threads(from))
	}

	if err := source.Create(ctx, &chapi.VmConfig{
		Cpus:    &chapi.CpusConfig{BootVcpus: 1, MaxVcpus: 1},
		Memory:  &chapi.MemoryConfig{Size: 256 << 20, Shared: true},
		Payload: chapi.PayloadConfig{Firmware: e.Firmware},
		Disks: []chapi.DiskConfig{
			{ID: "boot", Path: e.GuestDisk, Readonly: true, ImageType: "Raw"},
			{ID: "data", Path: data, ImageType: "Raw"},
		},
		Serial:  &chapi.ConsoleConfig{Mode: "Socket", Socket: "serial.sock"},
		Console: &chapi.ConsoleConfig{Mode: "Off"},
	}); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(to, "migrate.sock")
	received := make(chan error, 1)
	go func() {
		received <- target.ReceiveMigration(ctx, chapi.ReceiveMigrationData{ReceiverURL: "unix:" + socket}, nil)
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}

	if err := source.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(r.after + r.spread*time.Duration(i)/time.Duration(r.moves))
	console, before, after := chtest.DialSerial(t, filepath.Join(from, "serial.sock")), 0, 0
	if r.loop {
		console.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
		console.Send(t, "/ectobase-bars &")
		console.WaitFor(t, "ECTOBASE-BARS ", 10*time.Second)
		before = rounds(t, console)
	}
	time.Sleep(time.Until(start))

	leaving := false
	if r.detach {
		remove := func(id string) error {
			err := source.RemoveDevice(ctx, id)
			if errors.Is(err, context.DeadlineExceeded) {
				stuck("vm.remove-device of "+id, err)
			}
			return err
		}
		for range 200 {
			if err := remove("__rng"); err == nil || !strings.Contains(err.Error(), "Not allowed to remove") {
				t.Fatalf("vm.remove-device of the random device: %v, want a refusal", err)
			}
		}
		if err := remove("data"); err != nil {
			t.Fatal(err)
		}
		info, err := source.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		leaving = info.Has("data")
	}
	began := time.Now()
	if err := source.SendMigration(ctx, chapi.SendMigrationData{DestinationURL: "unix:" + socket}); errors.Is(err, context.DeadlineExceeded) {
		stuck("vm.send-migration", err)
	} else if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-received:
		if err != nil {
			t.Fatalf("vm.receive-migration: %v\nthe source: %s\nthe receiver: %s", err, vmmLog(from), vmmLog(to))
		}
	case <-time.After(moveLimit):
		stuck("the move", fmt.Errorf("waited %v", moveLimit))
	}
	took := time.Since(began)

	// The guest runs at the receiver, and so does its loop.
	info, err := target.Info(ctx)
	if err != nil || info.State != chapi.StateRunning {
		t.Fatalf("vm.info of the receiver: %+v, %v", info, err)
	}
	old := console
	console = chtest.DialSerial(t, filepath.Join(to, "serial.sock"))
	if r.loop {
		// On a busy host a round can take longer than two questions.
		after = rounds(t, console)
		for deadline := time.Now().Add(20 * time.Second); rounds(t, console) <= after; {
			if time.Now().After(deadline) {
				t.Fatalf("the loop stands still at %d rounds after the move\nthe receiver: %s", after, vmmLog(to))
			}
		}
	} else {
		chtest.WaitOutput(t, func() string { return old.Output() + console.Output() }, "ECTOBASE-PWRBTN", 60*time.Second)
		console.Send(t, "echo ALIVE-$((6 * 7))")
		console.WaitFor(t, "ALIVE-42", 10*time.Second)
	}
	for _, dir := range []string{from, to} {
		if log := vmmLog(dir); strings.Contains(log, "BAR") {
			t.Fatalf("a BAR did not move: %s", log)
		}
	}
	if r.detach && info.Has("data") {
		t.Fatal("the receiver has the disk that was detached")
	}
	t.Logf("moved in %v, rounds of the loop: %d soon after its start, %d after the move, the disk was still leaving: %v",
		took.Round(time.Millisecond), before, after, leaving)
}

var reRounds = regexp.MustCompile(`ROUNDS-(\d+)-`)

// rounds is how many rounds that loop has made. It waits for the first.
func rounds(t *testing.T, s *chtest.Serial) int {
	t.Helper()
	have := len(reRounds.FindAllString(s.Output(), -1))
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		s.Send(t, "echo ROUNDS-$(cat /tmp/rounds)-")
		for range 10 {
			time.Sleep(100 * time.Millisecond)
			if m := reRounds.FindAllStringSubmatch(s.Output(), -1); len(m) > have {
				n, _ := strconv.Atoi(m[len(m)-1][1])
				return n
			}
		}
	}
	t.Fatalf("the guest does not answer:\n%s", s.Output())
	return 0
}

// vmmLog is the end of the log of the VMM in dir.
func vmmLog(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "vmm.log"))
	return string(b[max(0, len(b)-2000):])
}

// threads is what each thread of the VMM in dir waits for, and its stack if there is a gdb.
func threads(dir string) string {
	pid, _ := os.ReadFile(filepath.Join(dir, "vmm.pid"))
	var out strings.Builder
	tasks, _ := filepath.Glob(filepath.Join("/proc", string(pid), "task", "*"))
	for _, task := range tasks {
		comm, _ := os.ReadFile(filepath.Join(task, "comm"))
		wchan, _ := os.ReadFile(filepath.Join(task, "wchan"))
		fmt.Fprintf(&out, "  %s in %s\n", bytes.TrimSpace(comm), wchan)
	}
	if stacks, err := exec.Command("gdb", "-p", string(pid), "-batch", "-ex", "thread apply all backtrace").Output(); err == nil {
		for line := range strings.Lines(string(stacks)) {
			if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "Thread") {
				out.WriteString("  " + line)
			}
		}
	}
	return out.String()
}
