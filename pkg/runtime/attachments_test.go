// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// rxPackets is what each network device of the test's namespace received:
// for a tap, what the guest sent on it.
func rxPackets(t *testing.T) map[string]int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/net/dev")
	if err != nil {
		t.Fatal(err)
	}
	rx := map[string]int{}
	for line := range strings.Lines(string(data)) {
		name, counters, ok := strings.Cut(line, ":")
		if f := strings.Fields(counters); ok && len(f) > 1 {
			n, err := strconv.Atoi(f[1])
			if err != nil {
				t.Fatalf("/proc/self/net/dev: %q", line)
			}
			rx[strings.TrimSpace(name)] = n
		}
	}
	return rx
}

// expectOwnTaps checks that machine id has exactly the interfaces nics, that
// each one's device in the VMM is on the tap of its own attachment, and
// returns the VMM's devices. The guest sends on one NIC at a time, found by
// the MAC address of the VMM's device: only that attachment's tap receives.
func (h *host) expectOwnTaps(t *testing.T, g guest, id, when string, nics ...*machinev1alpha1.Interface) []chapi.NetConfig {
	t.Helper()
	resp, err := h.client.GetMachine(t.Context(), &machinev1alpha1.GetMachineRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetMachine().GetInterfaces(); !slices.EqualFunc(got, nics, func(a, b *machinev1alpha1.Interface) bool { return proto.Equal(a, b) }) {
		t.Fatalf("%s: GetMachine's interfaces are %v, want %v", when, got, nics)
	}
	info, err := h.srv.client(id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Config.Net) != len(nics) {
		t.Fatalf("%s: the VMM has the nets %+v, want %d", when, info.Config.Net, len(nics))
	}
	for n, nic := range nics {
		dev := info.Net(interfaceID(nic.GetName()))
		if dev == nil {
			t.Fatalf("%s: the VMM has no device for %s", when, nic.GetName())
		}
		before := rxPackets(t)
		out := guestRun(t, g, fmt.Sprintf("d=$(grep -il %s /sys/class/net/*/address | cut -d/ -f5); ip addr add 10.9.%d.1/24 dev $d; ip link set $d up; "+
			"ping -c 2 -W 1 10.9.%d.2; ip link set $d down; ip addr flush dev $d", dev.Mac, n, n))
		after := rxPackets(t)
		for _, other := range nics {
			tap := other.GetDevice().GetTap().GetName()
			if got := after[tap] - before[tap]; (got > 0) != (other == nic) {
				t.Fatalf("%s: the guest sent on %s (attachment %s): tap %s of attachment %s received %d packets\n%s",
					when, nic.GetName(), nic.GetAttachmentId(), tap, other.GetAttachmentId(), got, out)
			}
		}
	}
	return info.Config.Net
}

// TestRestartKeepsEveryAttachment: a restart of the provider is another
// process (instance_id) and nothing else. A running VM with several
// interfaces, cold- and hot-plugged, one without a MAC address of its
// provider's, runs on; each device stays on the tap of its own attachment;
// and repeated calls are answered as before.
func TestRestartKeepsEveryAttachment(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	var nics []*machinev1alpha1.Interface
	for n := range 3 {
		nic := tapInterface(fmt.Sprintf("eth%d", n))
		nic.AttachmentId, nic.Mac = fmt.Sprintf("nic-%d", n), fmt.Sprintf("52:54:00:12:34:%02x", n)
		nics = append(nics, nic)
	}
	nics[1].Mac = ""
	r := ref(unique("m"), unique("machine"), 1)
	s := spec("", guestVolume(t))
	s.Interfaces = nics[:2]
	h.create(t, r, active, s)
	con := h.serial(t, r.Id)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	attach := func(nic *machinev1alpha1.Interface) error {
		_, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: nic})
		return err
	}
	if err := attach(nics[2]); err != nil {
		t.Fatal(err)
	}
	guestHas(t, con, "ls /sys/class/net", "eth2")
	for _, nic := range nics {
		if err := chtest.LinkUp(nic.GetDevice().GetTap().GetName()); err != nil {
			t.Fatal(err)
		}
	}
	// Gone if the guest ever boots again: its root is its initramfs.
	guestRun(t, con, "touch /same-boot")
	devices := h.expectOwnTaps(t, con, r.Id, "before the restart", nics...)
	process := h.instanceID(t)

	h.restart(t)
	if again := h.instanceID(t); again == process {
		t.Fatalf("the restarted provider still reports the instance_id %q", again)
	}
	h.wait(t, r.Id, "RUNNING after the restart", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	same := func(when string) {
		t.Helper()
		if got := h.expectOwnTaps(t, con, r.Id, when, nics...); !slices.Equal(got, devices) {
			t.Fatalf("%s: the VMM's nets are %+v, before the restart %+v", when, got, devices)
		}
	}
	same("after the restart")

	// What the computelet repeats, and what is done already.
	if _, err := h.client.CreateMachine(ctx, &machinev1alpha1.CreateMachineRequest{Ref: r, Mode: active, Spec: s}); err != nil {
		t.Fatalf("a repeated CreateMachine: %v", err)
	}
	for _, nic := range nics {
		if err := attach(nic); err != nil {
			t.Fatalf("a repeated AttachInterface of %s: %v", nic.GetName(), err)
		}
	}
	// A name is not an identity: another attachment of it is refused, and
	// so is its release.
	other := proto.CloneOf(nics[1])
	other.AttachmentId = "nic-other"
	if err := attach(other); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("AttachInterface of another attachment of eth1: %v, want CONFLICT", err)
	}
	detach := func(name, attachment string) error {
		_, err := h.client.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: name, AttachmentId: attachment})
		return err
	}
	if err := detach("eth1", "nic-2"); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("DetachInterface of eth1 naming eth2's attachment: %v, want CONFLICT", err)
	}
	same("after the repeated calls")

	// The release of one attachment leaves the others on their taps.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := detach("eth1", "nic-1")
		if err == nil {
			break
		}
		if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
			t.Fatalf("detaching eth1: %v", err)
		}
	}
	h.expectOwnTaps(t, con, r.Id, "after eth1's detach", nics[0], nics[2])
	guestHas(t, con, "ls /", "same-boot")
}
