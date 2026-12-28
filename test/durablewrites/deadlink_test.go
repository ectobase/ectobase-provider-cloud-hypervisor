// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package durablewrites

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// What a VMM leaves behind that is ended while its storage answers nothing, and
// who waits for it:
//
//   - a thread that is in the kernel (a discard is an ioctl, which no signal
//     interrupts): the machine has not ended before it is gone
//   - a request the block layer has, which outlives the process: the volume is
//     not let go of before it is answered (the kernel refuses the unmap), and no
//     other guest is started on the disk

// remains is what is left of a VMM and its requests.
type remains struct {
	unit     string // systemd's word on it, and its cgroup's tasks
	threads  string // the VMM's threads by name, state and wait, "" once it is gone
	inflight []int  // the requests of each of the machine's devices
}

func (r remains) String() string {
	return fmt.Sprintf("unit [%s], threads [%s], requests %v", r.unit, r.threads, r.inflight)
}

func (r remains) outstanding() (n int) {
	for _, i := range r.inflight {
		n += i
	}
	return n
}

func (m *machine) remains(vmm int) remains {
	var r remains
	out, _ := exec.Command("systemctl", "show", "-p", "LoadState,ActiveState,SubState,Result,TasksCurrent,ControlGroup", "--value", "ectobase-vm-"+m.src.Id+".service").Output()
	r.unit = strings.Join(strings.Fields(string(out)), " ")
	tasks, _ := filepath.Glob(vmmProc(vmm) + "/task/*/stat")
	count := map[string]int{}
	for _, f := range tasks {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		s := string(data)
		open, end := strings.Index(s, "("), strings.LastIndex(s, ")")
		state := strings.Fields(s[end+1:])[0]
		wchan, _ := os.ReadFile(filepath.Join(filepath.Dir(f), "wchan"))
		count[fmt.Sprintf("%s:%s:%s", s[open+1:end], state, wchan)]++
	}
	var names []string
	for n, c := range count {
		names = append(names, fmt.Sprintf("%s*%d", n, c))
	}
	sort.Strings(names)
	r.threads = strings.Join(names, " ")
	for _, d := range m.devs {
		r.inflight = append(r.inflight, inflight(d))
	}
	return r
}

// watchRemains logs every change of the unit and of whether a thread is left,
// until the returned function is called.
func (m *machine) watchRemains(t *testing.T, vmm int) (end func()) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		last := ""
		for {
			r := m.remains(vmm)
			if key := fmt.Sprint(strings.Split(r.unit, " /")[0], r.threads == ""); key != last {
				last = key
				t.Logf("%s %s", time.Now().Format("15:04:05.000"), r)
			}
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
	return func() { close(stop); wg.Wait() }
}

// onADeadLink cuts hostA's link under a guest that writes, flushes, reads and
// discards, and returns its VMM. stuck: with a thread of it in a discard, which
// no SIGKILL ends; else with none.
// Which it is is chance: about one cut in ten finds none.
func (m *machine) onADeadLink(t *testing.T, stuck bool) (vmm int) {
	t.Helper()
	vmm = vmmPID(t, m.src.Id)
	for range 90 {
		link(t, "loss 100%")
		time.Sleep(4 * time.Second)
		if r := m.remains(vmm); r.outstanding() > 0 && strings.Contains(r.threads, ":D:") == stuck {
			t.Logf("the link is dead: %s", r)
			return vmm
		}
		link(t, "delay 100ms")
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("no dead link with a thread in a discard: %v", stuck)
	return 0
}

// ended: the runtime says that the machine ended. No thread of its VMM is left
// then.
func (m *machine) ended(t *testing.T, what string, vmm int) remains {
	t.Helper()
	r := m.remains(vmm)
	t.Logf("%s %s: %s", time.Now().Format("15:04:05.000"), what, r)
	if r.threads != "" {
		t.Errorf("PRODUCT BUG: %s, and the VMM has threads left: %s", what, r)
	}
	return r
}

func over(s machinev1alpha1.MachineState) bool {
	return s == machinev1alpha1.MachineState_MACHINE_STATE_STOPPED || s == machinev1alpha1.MachineState_MACHINE_STATE_TERMINATED
}

// waitEnded waits until the runtime says that the machine ended; false after d.
func (m *machine) waitEnded(t *testing.T, vmm int, d time.Duration) bool {
	t.Helper()
	for start := time.Now(); time.Since(start) < d; time.Sleep(50 * time.Millisecond) {
		if st := m.source(t).GetState(); over(st) {
			m.ended(t, "reported "+st.String(), vmm)
			return true
		}
	}
	return false
}

func (m *machine) setPower(t *testing.T, p machinev1alpha1.Power) error {
	t.Helper()
	_, err := m.e.a.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: m.src, Power: p})
	return err
}

// TestPowerOffOnADeadLink: an ordinary power off, without a migration, of a
// guest whose storage answers nothing. The VMM hangs in its vm.shutdown and is
// killed; a thread of it stays in the kernel, and the machine PENDING, over a
// restart of the runtime too, until the storage answers. Nothing boots it
// meanwhile.
func TestPowerOffOnADeadLink(t *testing.T) {
	m := boot(t, load(t), "off", "", 2, "-writers 16 -mixed")
	vmm := m.onADeadLink(t, true)
	defer m.watchRemains(t, vmm)()
	start := time.Now()
	if err := m.setPower(t, machinev1alpha1.Power_POWER_OFF); err != nil {
		t.Fatal(err)
	}
	killed := func() bool {
		return strings.Contains(sh(t, "journalctl -u machineruntime --no-pager"), "killing the VMM of a machine to be powered off")
	}
	for !killed() {
		if m.waitEnded(t, vmm, time.Second) {
			t.Fatal("ended before it was killed")
		}
		if time.Since(start) > 4*time.Minute {
			t.Fatalf("PRODUCT BUG: the VMM is not killed 4 min after POWER_OFF: %s", m.remains(vmm))
		}
	}
	took := time.Since(start)
	t.Logf("killed %s after POWER_OFF", took.Round(100*time.Millisecond))
	if took < gracefulStop {
		t.Error("killed before the graceful timeout")
	}
	// Longer than systemd's stop job waits for the process.
	for _, restarted := range []bool{false, true} {
		if restarted {
			restart(t)
		}
		if m.waitEnded(t, vmm, 50*time.Second) {
			t.Fatalf("ended with the link dead, restarted %v", restarted)
		}
		if err := m.setPower(t, machinev1alpha1.Power_POWER_ON); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("POWER_ON after the kill, restarted %v: %v, want FAILED_PRECONDITION", restarted, err)
		}
	}
	link(t, "")
	if !m.waitEnded(t, vmm, 2*time.Minute) {
		t.Fatalf("the machine is %v 2 min after the link came back: %s", m.source(t).GetState(), m.remains(vmm))
	}
	if ev := chapi.LastOf(events(m.src.Id), 0, chapi.EventResumed, "booted"); ev != "booted" {
		t.Errorf("the guest was resumed: %s", names(events(m.src.Id)))
	}
}

func (m *machine) delete(t *testing.T) error {
	t.Helper()
	_, err := m.e.a.DeleteMachine(t.Context(), &machinev1alpha1.DeleteMachineRequest{Ref: m.src})
	return err
}

// unmapRefused: the kernel does not let go of a device with a request
// outstanding, which is what holds the volume back.
func (m *machine) unmapRefused(t *testing.T) {
	t.Helper()
	// While the test holds the devices open no unmap can take them away.
	for _, f := range m.held {
		_ = f.Close()
	}
	for i, img := range m.images {
		if inflight(m.devs[i]) == 0 {
			continue
		}
		out, err := exec.Command("timeout", "-s", "KILL", "10", "rbd", "device", "unmap", "-o", "noudev", m.e.HostA[img]).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "(16)") {
			t.Errorf("rbd unmap of %s with requests outstanding: %v: %s, want EBUSY", img, err, out)
		}
	}
}

// TestDeleteOnADeadLink: DeleteMachine kills the VMM, whose threads all end,
// and is OK at once. Its requests are outstanding still: the volume stays.
func TestDeleteOnADeadLink(t *testing.T) {
	m := boot(t, load(t), "gone", "", 2, "-writers 16 -mixed")
	vmm := m.onADeadLink(t, false)
	defer m.watchRemains(t, vmm)()
	if err := m.delete(t); err != nil {
		t.Fatal(err)
	}
	if r := m.ended(t, "deleted", vmm); r.outstanding() == 0 {
		t.Error("nothing is outstanding: the case shows nothing")
	}
	m.unmapRefused(t)
}

// TestDeleteOnADeadLinkStuck: a thread of the VMM is in the kernel, and
// DeleteMachine UNAVAILABLE until the storage answers.
func TestDeleteOnADeadLinkStuck(t *testing.T) {
	m := boot(t, load(t), "stuck", "", 2, "-writers 16 -mixed")
	vmm := m.onADeadLink(t, true)
	defer m.watchRemains(t, vmm)()
	start, back, last := time.Now(), false, ""
	for {
		called := time.Now()
		err := m.delete(t)
		if err == nil {
			break
		}
		if err.Error() != last {
			last = err.Error()
			t.Logf("DeleteMachine at %s, for %s: %v", called.Sub(start).Round(time.Second), time.Since(called).Round(time.Millisecond), err)
		}
		if status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
		// Longer than systemd's stop job waits for the process.
		if !back && time.Since(start) > 70*time.Second {
			m.unmapRefused(t)
			link(t, "")
			back = true
		}
		if time.Since(start) > 4*time.Minute {
			t.Fatal("the machine cannot be deleted with the link back")
		}
		time.Sleep(time.Second)
	}
	m.ended(t, "deleted", vmm)
	if !back {
		t.Error("PRODUCT BUG: deleted with the link dead")
	}
	if out := sh(t, "systemctl list-units --all --plain --no-legend 'ectobase-vm-"+m.src.Id+"*'"); strings.TrimSpace(out) != "" {
		t.Errorf("units are left: %s", out)
	}
}

// TestNoGuestBeforeTheOldRequestsEnded: a VMM is killed with writes in flight,
// and the machine made anew on the same devices, still staged, with the link
// dead. Its guest is not booted, and no disk is plugged, before every request
// of the old VMM is done, so none of the old guest's writes lands after one of
// the new guest's.
func TestNoGuestBeforeTheOldRequestsEnded(t *testing.T) {
	t.Run("krbd", func(t *testing.T) { noGuestBefore(t, "again") })
	// The volume plugin stages a device-mapper device over the mapping.
	t.Run("dm-linear", func(t *testing.T) { noGuestBefore(t, "mapped") })
}

func noGuestBefore(t *testing.T, image string) {
	m := boot(t, load(t), image, "", 2, "-writers 16 -mixed")
	trace(t)
	old := m.onADeadLink(t, false)
	if err := m.delete(t); err != nil {
		t.Fatal(err)
	}
	if r := m.ended(t, "deleted", old); r.outstanding() == 0 {
		t.Fatal("nothing is outstanding: the case shows nothing")
	}
	m.src = &machinev1alpha1.MachineRef{Id: unique("src"), MachineId: m.src.MachineId, Epoch: 3} // the cleanup deletes it
	create := func() error {
		_, err := m.e.a.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: m.src, Mode: active, Spec: spec(volume("boot", m.e.HostA[m.images[0]]))})
		return err
	}
	refused := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "disk boot ("+m.e.HostA[m.images[0]]+")") {
			t.Errorf("PRODUCT BUG: %s with the old guest's requests outstanding (%s): %v, want UNAVAILABLE, naming the disk", what, m.remains(old), err)
		}
		if st := m.source(t).GetState(); st != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
			t.Errorf("after %s the machine is %v, want PENDING", what, st)
		}
	}
	err := create()
	t.Logf("CreateMachine: %v", err)
	refused("CreateMachine", err)
	refused("POWER_ON", m.setPower(t, machinev1alpha1.Power_POWER_ON))
	restart(t)
	refused("CreateMachine after a restart", create())
	counted := m.watchCounts()
	link(t, "")
	start := time.Now()
	for err := create(); err != nil; err = create() {
		if status.Code(err) != codes.Unavailable || time.Since(start) > 2*time.Minute {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("booted %s after the link came back", time.Since(start).Round(10*time.Millisecond))
	for _, c := range counted() {
		t.Log(c)
	}
	vmm := vmmPID(t, m.src.Id)
	con := attach(t, m.e.a, m.src)
	waitText(t, con, "ECTOBASE-PWRBTN")
	if _, err := m.e.a.AttachVolume(t.Context(), &machinev1alpha1.AttachVolumeRequest{Ref: m.src, Volume: volume("data", m.e.HostA[m.images[1]]), Order: order()}); err != nil {
		t.Fatal(err)
	}
	if _, err := con.ask("[ -b /dev/vdc ] && echo DISK-''HERE", reHere, time.Minute); err != nil {
		t.Fatal(err)
	}
	// It writes the same blocks as the old guest did, each guest its own data.
	if err := con.send("/ectobase-io start -writers 16 -mixed /dev/vda /dev/vdc"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Second)
	goesOn(t, con, "write", "read", "flush", "discard")
	stored(t, con)

	last, first, count := map[string]time.Duration{}, map[string]time.Duration{}, map[int]int{}
	for _, r := range requests(t, endTrace(t), m.lower()) {
		count[r.tgid]++
		switch r.tgid {
		case old:
			if r.done == 0 {
				t.Errorf("a request of the old VMM never ended: %s", r)
			}
			last[r.dev] = max(last[r.dev], r.done)
		case vmm:
			if first[r.dev] == 0 {
				first[r.dev] = r.start
			}
		}
	}
	for _, d := range m.lower() {
		t.Logf("%s: the old VMM's last request ended at %s, the new one's first began at %s", d, last[d], first[d])
		if last[d] == 0 {
			t.Errorf("%s: the trace has no request of the old VMM that ended: the case shows nothing", d)
		} else if first[d] <= last[d] {
			t.Errorf("PRODUCT BUG: %s: the new guest's first request (%s) came before the old guest's last was done (%s)", d, first[d], last[d])
		}
	}
	t.Logf("requests by process: %v (old %d, new %d)", count, old, vmm)
}

// lower are the krbd devices of the machine's disks, which the block trace
// sees: device-mapper's own are not traced.
func (m *machine) lower() []string {
	var out []string
	for _, d := range m.devs {
		if s, _ := os.ReadDir("/sys/class/block/" + d + "/slaves"); len(s) == 1 {
			d = s[0].Name()
		}
		out = append(out, d)
	}
	return out
}

// queued is the number of requests in a device's stat: what it was given and
// has not ended. Its inflight leaves out what the driver has not begun.
func queued(dev string) int {
	data, err := os.ReadFile("/sys/class/block/" + dev + "/stat")
	if f := strings.Fields(string(data)); err == nil && len(f) > 8 {
		n, _ := strconv.Atoi(f[8])
		return n
	}
	return -1
}

// watchCounts samples what each disk's device, and the krbd device below it,
// say is outstanding, until the returned function is called, which says how
// they differed.
func (m *machine) watchCounts() (end func() []string) {
	stop, done := make(chan struct{}), make(chan struct{})
	lower := m.lower()
	type key struct{ inflight, stat, lowInflight, lowStat bool }
	seen := make([]map[key]int, len(m.devs))
	var changes []string
	last := make([]key, len(m.devs))
	go func() {
		defer close(done)
		for i := range seen {
			seen[i] = map[key]int{}
		}
		for {
			for i, d := range m.devs {
				// The upper device first: a request that ends between two reads
				// makes the lower one look emptier, not the upper one.
				n := [4]int{inflight(d), queued(d), inflight(lower[i]), queued(lower[i])}
				k := key{n[0] > 0, n[1] > 0, n[2] > 0, n[3] > 0}
				seen[i][k]++
				if k != last[i] {
					last[i] = k
					if len(changes) < 200 {
						changes = append(changes, fmt.Sprintf("%s %s inflight %d stat %d, %s inflight %d stat %d", time.Now().Format("15:04:05.000000"), d, n[0], n[1], lower[i], n[2], n[3]))
					}
				}
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	return func() []string {
		close(stop)
		<-done
		for i, d := range m.devs {
			changes = append(changes, fmt.Sprintf("%s over %s: samples by nonzero {inflight stat, below: inflight stat}: %v", d, lower[i], seen[i]))
		}
		return changes
	}
}

// TestNoGuestOnADiskThatIsNotCounted: with queue/iostats 0 the kernel counts
// no requests, so that none are to be seen says nothing.
func TestNoGuestOnADiskThatIsNotCounted(t *testing.T) {
	// krbd takes a 1 again only once it has no request left.
	t.Run("krbd", func(t *testing.T) { notCounted(t, "uncounted", true) })
	// device-mapper does at once, and the krbd device below still counts.
	t.Run("dm-linear", func(t *testing.T) { notCounted(t, "uncounted-dm", false) })
}

func notCounted(t *testing.T, image string, waits bool) {
	m := boot(t, load(t), image, "", 2, "-writers 16 -mixed")
	setting := "/sys/class/block/" + m.devs[0] + "/queue/iostats"
	sh(t, "echo 0 > "+setting)
	t.Cleanup(func() { sh(t, "echo 1 > "+setting) })
	time.Sleep(5 * time.Second)
	trace(t)
	// Its boot disk is not counted: onADeadLink goes by the other one.
	open := func(old int) (n int) {
		for _, r := range requests(t, peekTrace(t), m.lower()[:1]) {
			if r.tgid == old && r.done == 0 {
				n++
			}
		}
		return n
	}
	old := m.onADeadLink(t, false)
	if err := m.delete(t); err != nil {
		t.Fatal(err)
	}
	n := open(old)
	t.Logf("deleted: %s; the trace has %d requests of the old VMM on %s that have not ended", m.remains(old), n, m.lower()[0])
	if n == 0 {
		t.Fatal("nothing is outstanding: the case shows nothing")
	}
	if got := inflight(m.devs[0]); got != 0 {
		t.Errorf("%s counts %d requests with queue/iostats 0", m.devs[0], got)
	}
	m.src = &machinev1alpha1.MachineRef{Id: unique("src"), MachineId: m.src.MachineId, Epoch: 3}
	// No call may wait for the storage, which here only the test brings back.
	create := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		_, err := m.e.a.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: m.src, Mode: active, Spec: spec(volume("boot", m.e.HostA[m.images[0]]))})
		return err
	}
	refused := func(what, why string) {
		t.Helper()
		err := create()
		t.Logf("%s: %v", what, err)
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), why) {
			t.Errorf("PRODUCT BUG: %s: %v, want UNAVAILABLE and %q", what, err, why)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if g, err := m.e.a.GetMachine(ctx, &machinev1alpha1.GetMachineRequest{Id: m.src.Id}); err != nil || g.GetMachine().GetState() != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
			t.Errorf("PRODUCT BUG: %s: GetMachine: %v, %v; want PENDING", what, g, err)
		}
	}
	refused("not counted", setting+" is 0")
	began, wrote := time.Now(), make(chan struct{})
	go func() {
		_ = exec.Command("sh", "-c", "echo 1 > "+setting).Run()
		close(wrote)
	}()
	select {
	case <-wrote:
		if waits {
			t.Errorf("%s took a 1 with requests outstanding", setting)
		}
		refused("counted again since", "requests outstanding from before")
	case <-time.After(5 * time.Second):
		if !waits {
			t.Errorf("%s does not take a 1", setting)
		}
		// The kernel lets nobody read it meanwhile.
		for range 3 {
			refused("its setting waits", setting+" cannot be read")
		}
		daemon := strings.TrimSpace(sh(t, "systemctl show -P MainPID machineruntime.service"))
		waiting := sh(t, "grep -l '^State:.D' /proc/"+daemon+"/task/*/status | wc -l")
		t.Logf("threads of the runtime that read a queue's setting: %s", waiting)
		if strings.TrimSpace(waiting) != "1" {
			t.Errorf("PRODUCT BUG: %s threads of the runtime wait in the kernel, want 1", waiting)
		}
	}
	link(t, "")
	select {
	case <-wrote:
		t.Logf("%s is 1 after %s", setting, time.Since(began).Round(time.Millisecond))
	case <-time.After(2 * time.Minute):
		t.Fatal("queue/iostats cannot be set with the link back")
	}
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		err := create()
		if err == nil {
			break
		}
		if status.Code(err) != codes.Unavailable || time.Since(start) > 2*time.Minute {
			t.Fatal(err)
		}
	}
	if n := open(old); n > 0 {
		t.Errorf("PRODUCT BUG: a guest is booted with %d requests of the old VMM outstanding", n)
	}
	waitText(t, attach(t, m.e.a, m.src), "ECTOBASE-PWRBTN")
}

// firstBoot creates a machine while its storage answers nothing, with no
// request outstanding from before: its VMM hangs in the kernel, opening the
// disk.
func firstBoot(t *testing.T) (m *machine, vmm int, create func() error) {
	t.Helper()
	m = place(t, load(t), "first", 1)
	link(t, "loss 100%")
	time.Sleep(2 * time.Second)
	create = func() error {
		_, err := m.e.a.CreateMachine(t.Context(), &machinev1alpha1.CreateMachineRequest{Ref: m.src, Mode: active, Spec: spec(volume("boot", m.e.HostA[m.images[0]]))})
		return err
	}
	if err := create(); status.Code(err) != codes.Unavailable {
		t.Fatalf("CreateMachine on a dead link: %v, want UNAVAILABLE", err)
	}
	vmm = vmmPID(t, m.src.Id)
	r := m.remains(vmm)
	t.Logf("the first boot on a dead link: %s; events %s", r, names(events(m.src.Id)))
	if !strings.Contains(r.threads, ":D:") {
		t.Fatal("the VMM is not in the kernel: the case shows nothing")
	}
	if st := m.source(t).GetState(); st != machinev1alpha1.MachineState_MACHINE_STATE_PENDING {
		t.Errorf("the machine is %v, want PENDING", st)
	}
	return m, vmm, create
}

// TestFirstBootOnADeadLink: the machine starts by itself once the storage is
// back, in the VMM it had. Its guest then powers itself off, after a restart of
// the runtime, and is not started again by a repeated CreateMachine.
func TestFirstBootOnADeadLink(t *testing.T) {
	m, vmm, create := firstBoot(t)
	if err := create(); status.Code(err) != codes.Unavailable {
		t.Errorf("CreateMachine again: %v, want UNAVAILABLE", err)
	}
	restart(t)
	link(t, "")
	// Nobody asks for it meanwhile.
	back := time.Now()
	for chapi.LastOf(events(m.src.Id), 0, "booted") == "" {
		if time.Since(back) > 5*time.Minute {
			t.Fatalf("PRODUCT BUG: the machine does not start with the link back: %s; events %s", m.remains(vmm), names(events(m.src.Id)))
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("booted %s after the link came back; events %s", time.Since(back).Round(100*time.Millisecond), names(events(m.src.Id)))
	restart(t)
	con := attach(t, m.e.a, m.src)
	waitText(t, con, "ECTOBASE-PWRBTN")
	if got := vmmPID(t, m.src.Id); got != vmm {
		t.Errorf("the VMM is %d, was %d", got, vmm)
	}
	if err := con.send("poweroff -f"); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); m.source(t).GetState() != machinev1alpha1.MachineState_MACHINE_STATE_STOPPED; time.Sleep(200 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			t.Fatalf("the machine is %v a minute after the guest powered itself off", m.source(t).GetState())
		}
	}
	if err := create(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	ev := names(events(m.src.Id))
	if st := m.source(t).GetState(); st != machinev1alpha1.MachineState_MACHINE_STATE_STOPPED || strings.Count(ev, "booting") != 1 {
		t.Errorf("PRODUCT BUG: after a repeated CreateMachine the machine is %v; events %s", st, ev)
	}
}

// TestDeleteOfAFirstBootOnADeadLink: UNAVAILABLE until the VMM is out of the
// kernel.
func TestDeleteOfAFirstBootOnADeadLink(t *testing.T) {
	m, vmm, _ := firstBoot(t)
	start, back := time.Now(), false
	for {
		err := m.delete(t)
		if err == nil {
			break
		}
		if status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
		if !back && time.Since(start) > 30*time.Second {
			t.Logf("after %s: %v", time.Since(start).Round(time.Second), err)
			link(t, "")
			back = true
		}
		if time.Since(start) > 5*time.Minute {
			t.Fatal("the machine cannot be deleted with the link back")
		}
		time.Sleep(time.Second)
	}
	m.ended(t, "deleted", vmm)
	if !back {
		t.Error("PRODUCT BUG: deleted with the link dead")
	}
}
