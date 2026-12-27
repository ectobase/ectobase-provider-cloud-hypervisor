// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package durablewrites

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// What the guest waits for is what its VMM submitted: cloud-hypervisor issues
// a raw disk's reads, writes and flushes through io_uring, and a discard as
// an ioctl on the disk's own thread, which submits a no-op to the ring once
// the ioctl returned. Those are traced and paired (submissions); that decides.
//
// The block layer below is a second view (requests), as it merges and splits
// what was submitted. A device's inflight count does not say whose requests it counts, and udev
// probes a disk whose writer closed it, so once the source's VMM exits. The
// block layer's accounting events, which start and end what inflight counts,
// name the process. The merges are traced with them: a front merge moves a
// request's first sector, by which its end is found, and a request merged into
// another ends with that one.

const tracing = "/sys/kernel/tracing/"

// request is one request of the block layer; done is zero while it is
// outstanding. The times are CLOCK_MONOTONIC.
type request struct {
	dev, kind, comm string
	tgid            int // -1: not known
	start, done     time.Duration
	lines           []string // of the trace, on the request
}

func (r request) String() string {
	return fmt.Sprintf("%s %s of %s (%d) %s-%s:\n%s", r.dev, r.kind, r.comm, r.tgid, r.start, r.done, strings.Join(r.lines, ""))
}

// trace records every request from now on, until requests reads them. It
// returns once those that began before are done, as the trace does not have
// them: the storage must answer.
func trace(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(tracing + "trace"); err != nil {
		sh(t, "mount -t tracefs tracefs "+tracing)
	}
	for _, s := range [][2]string{
		{"tracing_on", "0"}, {"trace_clock", "mono"}, {"buffer_size_kb", "65536"}, {"saved_cmdlines_size", "8192"},
		{"options/record-tgid", "1"}, {"trace", "\n"},
		{"events/block/block_io_start/enable", "1"}, {"events/block/block_io_done/enable", "1"},
		{"events/block/block_bio_frontmerge/enable", "1"}, {"events/block/block_rq_merge/enable", "1"},
		{"events/io_uring/io_uring_submit_req/enable", "1"}, {"events/io_uring/io_uring_complete/enable", "1"},
		{"events/syscalls/sys_enter_ioctl/filter", "cmd == 0x1277 || cmd == 0x127f"}, // BLKDISCARD, BLKZEROOUT
		{"events/syscalls/sys_enter_ioctl/enable", "1"}, {"tracing_on", "1"},
	} {
		if err := os.WriteFile(tracing+s[0], []byte(s[1]), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.WriteFile(tracing+"tracing_on", []byte("0"), 0)
		_ = os.WriteFile(tracing+"events/enable", []byte("0"), 0)
	})
	time.Sleep(3 * time.Second) // a request takes some 100 ms (boot's link)
}

// comm-TID (TGID) [CPU] flags secs.usecs: event: MAJ,MIN KIND [BYTES ()] SECTOR + N ...
var reTrace = regexp.MustCompile(`^\s*(.+)-(\d+)\s+\(\s*([\d-]+)\)\s+\[\d+\]\s+\S+\s+(\d+)\.(\d+): (block_\w+): (\d+,\d+) (\S+) (?:\d+ \(.*?\) )?(\d+) \+ (\d+)`)

// endTrace ends the trace and returns its lines; none may be missing.
func endTrace(t *testing.T) []string {
	t.Helper()
	if err := os.WriteFile(tracing+"tracing_on", []byte("0"), 0); err != nil {
		t.Fatal(err)
	}
	if out := sh(t, "cat "+tracing+"per_cpu/cpu*/stats | grep -E '^(overrun|dropped events)' | grep -v ': 0$' || true"); strings.TrimSpace(out) != "" {
		t.Fatalf("the trace lost events: %s", out)
	}
	data, err := os.ReadFile(tracing + "trace")
	if err != nil {
		t.Fatal(err)
	}
	return slices.Collect(strings.Lines(string(data)))
}

// peekTrace is the trace so far, which goes on.
func peekTrace(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(tracing + "trace")
	if err != nil {
		t.Fatal(err)
	}
	return slices.Collect(strings.Lines(string(data)))
}

// submission is one request the VMM submitted for its guest; done is zero
// without a completion.
type submission struct {
	op, disk    string // disk: the thread, vol-<name>_q<queue>
	start, done time.Duration
	line        string
}

var (
	reEvent  = regexp.MustCompile(`^\s*(.+)-(\d+)\s+\(\s*([\d-]+)\)\s+\[\d+\]\s+\S+\s+(\d+)\.(\d+): (.*)$`)
	reSubmit = regexp.MustCompile(`^io_uring_submit_req: ring (\S+), req (\S+), user_data (\S+), opcode (\w+),`)
	reReaped = regexp.MustCompile(`^io_uring_complete: ring (\S+), req (\S+), user_data (\S+), result (-?\d+)`)
)

// submissions are what the VMM vmm submitted, each with its completion.
func submissions(t *testing.T, lines []string, vmm int) []submission {
	t.Helper()
	var out []submission
	open := map[string]int{}   // by ring, request and user_data
	ioctls := map[string]int{} // by thread
	for _, line := range lines {
		if !strings.Contains(line, ": io_uring_") && !strings.Contains(line, ": sys_ioctl(") {
			continue
		}
		e := reEvent.FindStringSubmatch(strings.TrimRight(line, "\n"))
		if e == nil {
			t.Fatalf("the trace has an unknown line: %q", line)
		}
		secs, _ := strconv.Atoi(e[4])
		usecs, _ := strconv.Atoi(e[5])
		at := time.Duration(secs)*time.Second + time.Duration(usecs)*time.Microsecond
		ours := e[3] == strconv.Itoa(vmm) || strings.Trim(e[3], "-") == ""
		switch {
		case strings.HasPrefix(e[6], "sys_ioctl("):
			if ours {
				ioctls[e[2]] = len(out)
				out = append(out, submission{op: "DISCARD", disk: e[1], start: at, line: line})
			}
		case strings.HasPrefix(e[6], "io_uring_submit_req:"):
			f := reSubmit.FindStringSubmatch(e[6])
			if f == nil {
				t.Fatalf("the trace has an unknown line: %q", line)
			}
			if !ours {
				continue
			}
			if i, ok := ioctls[e[2]]; ok { // the thread went on: its ioctl returned
				out[i].done = at
				delete(ioctls, e[2])
			}
			key := strings.Join(f[1:4], " ")
			if i, ok := open[key]; ok {
				t.Fatalf("submitted twice without a completion:\n%s%s", out[i].line, line)
			}
			open[key] = len(out)
			out = append(out, submission{op: f[4], disk: e[1], start: at, line: line})
		case strings.HasPrefix(e[6], "io_uring_complete:"):
			f := reReaped.FindStringSubmatch(e[6])
			if f == nil {
				t.Fatalf("the trace has an unknown line: %q", line)
			}
			key := strings.Join(f[1:4], " ")
			if i, ok := open[key]; ok { // none: submitted before the trace, or not the VMM's
				out[i].done = at
				delete(open, key)
			}
		}
	}
	return out
}

// requests are the traced requests of the devices.
func requests(t *testing.T, lines, devs []string) []request {
	t.Helper()
	names := map[string]string{}
	for _, d := range devs {
		n, err := os.ReadFile("/sys/class/block/" + d + "/dev")
		if err != nil {
			t.Fatal(err)
		}
		names[strings.ReplaceAll(strings.TrimSpace(string(n)), ":", ",")] = d
	}
	var out []request
	open := map[string][]int{} // by device, operation and first sector
	for _, line := range lines {
		if !strings.Contains(line, ": block_") {
			continue
		}
		f := reTrace.FindStringSubmatch(line)
		if f == nil {
			t.Fatalf("the trace has an unknown line: %q", line)
		}
		dev, ok := names[f[7]]
		if !ok {
			continue
		}
		secs, _ := strconv.Atoi(f[4])
		usecs, _ := strconv.Atoi(f[5])
		at := time.Duration(secs)*time.Second + time.Duration(usecs)*time.Microsecond
		op := "F"
		if i := strings.IndexAny(f[8], "RWD"); i >= 0 {
			op = f[8][i : i+1]
		}
		sector, _ := strconv.Atoi(f[9])
		sectors, _ := strconv.Atoi(f[10])
		keyOf := func(sector int) string { return fmt.Sprint(f[7], op, sector) }
		key := keyOf(sector)
		switch f[6] {
		case "block_io_start":
			tgid, err := strconv.Atoi(f[3])
			if err != nil {
				tgid = -1
			}
			open[key] = append(open[key], len(out))
			out = append(out, request{dev: dev, kind: f[8], comm: f[1], tgid: tgid, start: at, lines: []string{line}})
		case "block_bio_frontmerge":
			if q := open[keyOf(sector+sectors)]; len(q) > 0 {
				i := q[len(q)-1]
				out[i].lines = append(out[i].lines, line)
				open[keyOf(sector+sectors)] = q[:len(q)-1]
				open[key] = append(open[key], i)
			}
		case "block_io_done", "block_rq_merge":
			if q := open[key]; len(q) > 0 { // none: it began before the trace
				out[q[0]].done = at
				out[q[0]].lines = append(out[q[0]].lines, line)
				open[key] = q[1:]
			}
		}
	}
	return out
}

// failedWrites are the kernel's words on writes, flushes and discards of the
// devices that failed. Of a source whose client was cut off right after the
// handover, every one that was outstanding then is among them.
func failedWrites(t *testing.T, devs []string, since time.Duration) []string {
	t.Helper()
	re := regexp.MustCompile(`I/O error, dev (\S+), sector \d+ op 0x\w+:\((\w+)\)`)
	var out []string
	for line := range strings.Lines(sh(t, "dmesg")) {
		f := re.FindStringSubmatch(line)
		if f == nil || f[2] == "READ" || !slices.Contains(devs, f[1]) {
			continue
		}
		at, err := strconv.ParseFloat(strings.TrimSpace(line[1:strings.Index(line, "]")]), 64)
		if err != nil || time.Duration(at*float64(time.Second)) >= since {
			out = append(out, line)
		}
	}
	return out
}

// monotonic is the CLOCK_MONOTONIC time of a wall-clock time.
func monotonic(t *testing.T, at time.Time) time.Duration {
	t.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ts.Nano()) - time.Since(at.Round(0))
}

// machineProc is the /proc of the machine that runs the test, where hostA is a
// container (nix/vmtest). The kernel names processes by its ids.
const machineProc = "/run/host/proc"

// vmmPID is the process id of machine id's VMM on hostA, as the kernel's trace
// has it.
func vmmPID(t *testing.T, id string) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(sh(t, "systemctl show -P MainPID ectobase-vm-"+id+".service")))
	if err != nil || pid == 0 {
		t.Fatalf("the VMM of %s has no pid: %v", id, err)
	}
	if _, err := os.Stat(machineProc); err != nil {
		return pid
	}
	ours, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatal(err)
	}
	all, _ := filepath.Glob(machineProc + "/[0-9]*")
	for _, dir := range all {
		if ns, err := os.Readlink(dir + "/ns/pid"); err != nil || ns != ours {
			continue
		}
		status, _ := os.ReadFile(dir + "/status")
		_, ids, _ := strings.Cut(string(status), "\nNSpid:")
		ids, _, _ = strings.Cut(ids, "\n")
		if f := strings.Fields(ids); len(f) > 0 && f[len(f)-1] == strconv.Itoa(pid) {
			pid, _ = strconv.Atoi(f[0])
			return pid
		}
	}
	t.Fatalf("the VMM of %s, %d here, is not in %s", id, pid, machineProc)
	return 0
}

// vmmProc is the directory of a VMM below /proc.
func vmmProc(pid int) string {
	if _, err := os.Stat(machineProc); err == nil {
		return filepath.Join(machineProc, strconv.Itoa(pid))
	}
	return filepath.Join("/proc", strconv.Itoa(pid))
}

// vcpuTime is the CPU time, in ticks, the vCPUs of the VMM pid have used.
func vcpuTime(t *testing.T, pid int) int {
	t.Helper()
	tasks, _ := filepath.Glob(vmmProc(pid) + "/task/*/stat")
	sum, n := 0, 0
	for _, f := range tasks {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		s := string(data)
		if !strings.Contains(s, "(vcpu") {
			continue
		}
		n++
		fields := strings.Fields(s[strings.LastIndex(s, ")")+1:])
		for _, i := range []int{11, 12} { // utime, stime
			v, _ := strconv.Atoi(fields[i])
			sum += v
		}
	}
	if n == 0 {
		t.Fatalf("the VMM %d has no vCPU threads", pid)
	}
	return sum
}
