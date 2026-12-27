// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Package pausedreceive checks the paused receive across two hosts (design
// §4.22.2; specs #51–#53): a guest of four vCPUs, each running a counter,
// live-migrates over TLS through both hosts' relays, from hostA to hostB,
// with the --live-migration-min-uptime mitigation on and no shared
// writable disk (each host boots the guest from its own read-only copy of
// the test image). Its VM test (nix/vmtest/paused-receive.py) runs it on
// hostA, which reaches hostB's MachineRuntime, its vCPU probe and its
// daemon's restart through forwarded sockets (ECTOBASE_LM_*).
package pausedreceive

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/capability"
	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
)

const (
	active = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE
	target = corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET
	vcpus  = 4
	// stillFor is how long the received guest is watched for any sign of
	// execution, before and again after the provider's restart.
	stillFor = 8 * time.Second
)

func unique(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

// host is one host's MachineRuntime, and the endpoints of its VM test.
type host struct {
	name string
	mr   machinev1alpha1.MachineRuntimeClient
	id   identityv1alpha1.IdentityClient
	// vcpus is host:port of its vCPU probe (ectobase-vcpus), restart of
	// its daemon's restart (restart-machineruntime); "" when it has none.
	vcpus, restart string
}

func dialHost(t *testing.T, name string) *host {
	t.Helper()
	env := "ECTOBASE_LM_" + strings.ToUpper(name)
	machine := os.Getenv(env + "_MACHINE")
	if machine == "" {
		t.Skipf("%s_MACHINE is not set: run in the NixOS VM test (make test-vm-paused-receive)", env)
	}
	c, err := socket.Dial("unix://" + machine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &host{
		name: name, mr: machinev1alpha1.NewMachineRuntimeClient(c), id: identityv1alpha1.NewIdentityClient(c),
		vcpus: os.Getenv(env + "_VCPUS"), restart: os.Getenv(env + "_RESTART"),
	}
}

// ask sends line to the TCP service at addr and returns its answer's
// lines up to "end".
func ask(t *testing.T, addr, line string, timeout time.Duration) []string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := fmt.Fprintln(conn, line); err != nil {
		t.Fatal(err)
	}
	var lines []string
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		if sc.Text() == "end" {
			return lines
		}
		lines = append(lines, sc.Text())
	}
	t.Fatalf("%s answered %q without its end: %v", addr, lines, sc.Err())
	return nil
}

// vcpuTicks is the CPU time (clock ticks) of each vCPU thread of machine
// id's VMM, by thread name (vcpu0 …), from h's probe: the VMM's own
// account of what each vCPU ran.
func (h *host) vcpuTicks(t *testing.T, id string) map[string]int {
	t.Helper()
	ticks := map[string]int{}
	for _, l := range ask(t, h.vcpus, id, 10*time.Second) {
		name, n, ok := strings.Cut(l, " ")
		v, err := strconv.Atoi(n)
		if !ok || err != nil {
			t.Fatalf("%s's vCPU probe: %q", h.name, l)
		}
		ticks[name] = v
	}
	if len(ticks) != vcpus {
		t.Fatalf("%s's vCPU probe for %s: %v, want %d vCPUs", h.name, id, ticks, vcpus)
	}
	return ticks
}

// restartDaemon restarts h's MachineRuntime daemon; its VMMs and relays,
// units of their own, run on.
func (h *host) restartDaemon(t *testing.T) {
	t.Helper()
	if got := ask(t, h.restart, "restart", 2*time.Minute); len(got) != 1 || got[0] != "restarted" {
		t.Fatalf("restarting %s's daemon: %q", h.name, got)
	}
}

// console is a session on a machine's serial console (Exec).
type console struct {
	stream machinev1alpha1.MachineRuntime_ExecClient
	mu     sync.Mutex
	out    strings.Builder
}

func (h *host) exec(t *testing.T, ref *machinev1alpha1.MachineRef) *console {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, err := h.mr.Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ExecRequest{Input: &machinev1alpha1.ExecRequest_Start{Start: &machinev1alpha1.ExecStart{Ref: ref}}}); err != nil {
		t.Fatal(err)
	}
	c := &console{stream: stream}
	go func() {
		for {
			resp, err := stream.Recv()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.out.Write(resp.GetStdout())
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *console) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *console) send(t *testing.T, line string) {
	t.Helper()
	if err := c.stream.Send(&machinev1alpha1.ExecRequest{Input: &machinev1alpha1.ExecRequest_Stdin{Stdin: []byte(line + "\n")}}); err != nil {
		t.Fatal(err)
	}
}

// run sends line until the output from offset from matches re (a line
// sent while the guest boots is lost), and returns the submatches.
func (c *console) run(t *testing.T, line string, re *regexp.Regexp) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		from := len(c.output())
		c.send(t, line)
		for wait := time.Now().Add(3 * time.Second); time.Now().Before(wait); time.Sleep(200 * time.Millisecond) {
			if m := re.FindStringSubmatch(c.output()[from:]); m != nil {
				return m
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q never answered %s; got:\n%s", line, re, tail(c.output()))
		}
	}
}

func tail(s string) string {
	if len(s) > 3000 {
		return "…" + s[len(s)-3000:]
	}
	return s
}

// heartbeat matches a vCPU counter's line: HB-<cpu>-<count>.
var heartbeat = regexp.MustCompile(`HB-(\d)-(\d+)`)

// beats are the highest count of each vCPU's counter in out.
func beats(out string) map[string]int {
	last := map[string]int{}
	for _, m := range heartbeat.FindAllStringSubmatch(out, -1) {
		n, _ := strconv.Atoi(m[2])
		last[m[1]] = max(last[m[1]], n)
	}
	return last
}

// allBeat waits until each vCPU's counter printed past after's count in
// c's output from offset from, and returns the counts.
func (c *console) allBeat(t *testing.T, from int, after map[string]int) map[string]int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		got := beats(c.output()[from:])
		done := 0
		for cpu := range vcpus {
			k := strconv.Itoa(cpu)
			if got[k] > after[k] {
				done++
			}
		}
		if done == vcpus {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("not every vCPU's counter advanced past %v: %v", after, got)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (h *host) wait(t *testing.T, id, what string, cond func(*machinev1alpha1.Machine) bool) *machinev1alpha1.Machine {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		resp, err := h.mr.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: id})
		if err == nil && cond(resp.GetMachine()) {
			return resp.GetMachine()
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: machine %s: waited for %s; last %v, %v", h.name, id, what, resp.GetMachine(), err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// instanceID is the instance_id of h's daemon process.
func (h *host) instanceID(t *testing.T) string {
	t.Helper()
	info, err := h.id.GetInfo(t.Context(), &identityv1alpha1.GetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.GetInstanceId() == "" {
		t.Fatalf("%s reports no instance_id", h.name)
	}
	return info.GetInstanceId()
}

func isState(st machinev1alpha1.MachineState) func(*machinev1alpha1.Machine) bool {
	return func(m *machinev1alpha1.Machine) bool { return m.GetState() == st }
}

// receivedPaused is a target that holds attempt's guest, paused.
func receivedPaused(attempt string) func(*machinev1alpha1.Machine) bool {
	return func(m *machinev1alpha1.Machine) bool {
		return m.GetState() == machinev1alpha1.MachineState_MACHINE_STATE_PAUSED &&
			m.GetReceive().GetState() == machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_RECEIVED_PAUSED &&
			m.GetReceive().GetAttemptId() == attempt
	}
}

// still checks that machine ref on h executes nothing: its state is
// received-paused, no vCPU thread ran since base, and c (a console on it,
// may be nil) printed no counter from offset from.
func (h *host) still(t *testing.T, ref *machinev1alpha1.MachineRef, attempt string, base map[string]int, c *console, from int, when string) {
	t.Helper()
	resp, err := h.mr.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: ref.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if !receivedPaused(attempt)(resp.GetMachine()) {
		t.Fatalf("%s: the target is %v (receive %v), want PAUSED, RECEIVED_PAUSED of %s", when, resp.GetMachine().GetState(), resp.GetMachine().GetReceive(), attempt)
	}
	now := h.vcpuTicks(t, ref.GetId())
	for name, n := range now {
		// A paused vCPU thread sleeps; a running one spins its counter.
		if n-base[name] > 1 {
			t.Fatalf("%s: vCPU %s of the paused target ran %d ticks (%v -> %v)", when, name, n-base[name], base, now)
		}
	}
	if c != nil {
		if got := beats(c.output()[from:]); len(got) != 0 {
			t.Fatalf("%s: the paused target's guest printed its counters %v", when, got)
		}
	}
	t.Logf("%s: PAUSED, RECEIVED_PAUSED; vCPU ticks %v (from %v); no counter printed", when, now, base)
}

// TestPausedReceiveAcrossHosts: hostB receives the guest paused; it runs
// no instruction until Promote (every vCPU's thread time and counter stand
// still, also across a restart of hostB's provider daemon); Promote resumes
// it once, and every vCPU's counter goes on from where it was.
func TestPausedReceiveAcrossHosts(t *testing.T) {
	a, b := dialHost(t, "host_a"), dialHost(t, "host_b")
	disk := os.Getenv("ECTOBASE_LM_DISK")
	if disk == "" || b.vcpus == "" || b.restart == "" {
		t.Fatal("ECTOBASE_LM_DISK, ECTOBASE_LM_HOST_B_VCPUS and ECTOBASE_LM_HOST_B_RESTART are required")
	}
	ctx := t.Context()
	for _, h := range []*host{a, b} {
		info, err := h.id.GetInfo(ctx, &identityv1alpha1.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if caps := info.GetCapabilities(); !capability.LiveMigrationEligible(caps) {
			t.Fatalf("%s is not eligible for live migration: %v", h.name, caps)
		}
	}
	spec := func() *machinev1alpha1.MachineSpec {
		return &machinev1alpha1.MachineSpec{
			Resources: &machinev1alpha1.Resources{CpuMillis: vcpus * 1000, MemoryBytes: 512 << 20},
			Power:     machinev1alpha1.Power_POWER_ON,
			// Each host's own copy, read-only: nothing writable is shared.
			Volumes: []*machinev1alpha1.Volume{{Name: "root", Bus: "virtio", ReadOnly: true, Device: &corev1alpha1.VolumeDevice{
				Kind: &corev1alpha1.VolumeDevice_BlockPath{BlockPath: disk}}}},
		}
	}
	mid := unique("machine")
	src := &machinev1alpha1.MachineRef{Id: unique("m"), MachineId: mid, Epoch: 1}
	dst := &machinev1alpha1.MachineRef{Id: unique("m"), MachineId: mid, Epoch: 2}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = a.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: src})
		_, _ = b.mr.DeleteMachine(ctx, &machinev1alpha1.DeleteMachineRequest{Ref: dst})
	})

	// hostA: the guest runs a counter on each vCPU.
	if _, err := a.mr.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: src, Mode: active, Spec: spec()}); err != nil {
		t.Fatal(err)
	}
	a.wait(t, src.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	conA := a.exec(t, src)
	if m := conA.run(t, "echo CPUS-$(grep -c ^processor /proc/cpuinfo)", regexp.MustCompile(`CPUS-(\d+)`)); m[1] != strconv.Itoa(vcpus) {
		t.Fatalf("the guest has %s CPUs, want %d", m[1], vcpus)
	}
	conA.send(t, fmt.Sprintf(`for c in $(seq 0 %d); do taskset -c $c sh -c "i=0; while :; do i=\$((i+1)); case \$i in *0000) echo HB-$c-\$i;; esac; done" & done`, vcpus-1))
	onA := conA.allBeat(t, 0, nil)
	t.Logf("hostA: every vCPU counts: %v", onA)

	// hostB: the target, prepared for the attempt.
	if _, err := b.mr.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: dst, Mode: target, Spec: spec()}); err != nil {
		t.Fatal(err)
	}
	b.wait(t, dst.Id, "AWAITING_MIGRATION", isState(machinev1alpha1.MachineState_MACHINE_STATE_AWAITING_MIGRATION))
	attempt := unique("attempt")
	prep, err := b.mr.PrepareMigration(ctx, &machinev1alpha1.PrepareMigrationRequest{Ref: dst, AttemptId: attempt})
	if err != nil {
		t.Fatal(err)
	}

	// The migration, over TLS between the relays; Migrate waits out the
	// min-uptime mitigation (FAILED_PRECONDITION, transient).
	start := time.Now()
	for {
		_, err := a.mr.Migrate(ctx, &machinev1alpha1.MigrateRequest{Ref: src, TargetEndpoint: prep.GetEndpoint(), AttemptId: attempt})
		if err == nil {
			break
		}
		if status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" || time.Since(start) > 2*time.Minute {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
	m := a.wait(t, src.Id, "a terminal phase", func(m *machinev1alpha1.Machine) bool {
		switch m.GetMigration().GetPhase() {
		case machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED, machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED, machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED:
			return true
		}
		return false
	})
	if m.GetMigration().GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("the migration: %v", m.GetMigration())
	}
	t.Logf("migration SUCCEEDED %v after the first Migrate", time.Since(start).Round(time.Millisecond))
	lastOnA := beats(conA.output())

	// The source's SUCCEEDED came after hostB persisted RECEIVED_PAUSED.
	resp, err := b.mr.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: dst.Id})
	if err != nil {
		t.Fatal(err)
	}
	if !receivedPaused(attempt)(resp.GetMachine()) {
		t.Fatalf("hostB right after SUCCEEDED: %v (receive %v), want PAUSED, RECEIVED_PAUSED", resp.GetMachine().GetState(), resp.GetMachine().GetReceive())
	}
	base := b.vcpuTicks(t, dst.Id)
	conB := b.exec(t, dst)
	time.Sleep(stillFor)
	b.still(t, dst, attempt, base, conB, 0, "paused")

	// UpdatePower never resumes it.
	for _, p := range []machinev1alpha1.Power{machinev1alpha1.Power_POWER_ON, machinev1alpha1.Power_POWER_OFF} {
		_, err := b.mr.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: dst, Power: p})
		if eristatus.Reason(err) != eristatus.ReasonPromotionRequired {
			t.Fatalf("UpdatePower %v of the received target: %v, want PROMOTION_REQUIRED", p, err)
		}
	}
	b.still(t, dst, attempt, base, conB, 0, "after UpdatePower")

	// A restart of hostB's daemon observes only. The console went with the
	// old daemon; the vCPU threads' time covers the gap.
	before := b.instanceID(t)
	b.restartDaemon(t)
	if again := b.instanceID(t); again == before {
		t.Fatalf("hostB's daemon has the instance_id %q before and after its restart", again)
	}
	b.wait(t, dst.Id, "the target after the restart", receivedPaused(attempt))
	conB = b.exec(t, dst)
	time.Sleep(stillFor)
	b.still(t, dst, attempt, base, conB, 0, "after the daemon's restart")

	// Promote resumes it, once: every vCPU's counter goes on.
	from := len(conB.output())
	for i := range 2 {
		p, err := b.mr.Promote(ctx, &machinev1alpha1.PromoteRequest{Ref: dst, AttemptId: attempt})
		if err != nil {
			t.Fatalf("Promote #%d: %v", i+1, err)
		}
		if p.GetMachine().GetMode() != active {
			t.Fatalf("Promote #%d: mode %v", i+1, p.GetMachine().GetMode())
		}
	}
	got := b.wait(t, dst.Id, "RUNNING and PROMOTED", func(m *machinev1alpha1.Machine) bool {
		return m.GetState() == machinev1alpha1.MachineState_MACHINE_STATE_RUNNING &&
			m.GetReceive().GetState() == machinev1alpha1.MigrationReceiveState_MIGRATION_RECEIVE_STATE_PROMOTED
	})
	onB := conB.allBeat(t, from, nil)
	t.Logf("hostB after Promote: %v; every vCPU counts on (last seen on hostA %v)", got.GetState(), lastOnA)
	for cpu, n := range onB {
		if n < lastOnA[cpu] {
			t.Fatalf("vCPU %s's counter is %d on hostB, below %d on hostA: the guest did not go on from where it was", cpu, n, lastOnA[cpu])
		}
	}
	// On a fast host every counter has counted before each vCPU ran for 100 ms.
	after := b.vcpuTicks(t, dst.Id)
	for deadline := time.Now().Add(30 * time.Second); ; after = b.vcpuTicks(t, dst.Id) {
		slow := ""
		for name, n := range after {
			if n-base[name] < 10 {
				slow = name
			}
		}
		if slow == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("vCPU %s barely ran after Promote: %v -> %v", slow, base, after)
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("vCPU ticks after Promote: %v (paused at %v)", after, base)
}
