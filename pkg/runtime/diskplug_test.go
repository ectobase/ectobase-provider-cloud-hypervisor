// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// betweenAPI is between the daemon and a machine's VMM for a test: it passes each API
// request on, and its answer back.
type betweenAPI struct {
	// request is asked before a request is passed on, answer once the VMM has answered it.
	// If one says false, the daemon's connection ends without an answer.
	request, answer func(endpoint string) bool
	// change, if set, may put another answer in the place of the VMM's.
	change func(endpoint string, r *http.Response)
}

// between puts b into the API socket of machine id, until remove.
func (h *host) between(t *testing.T, id string, b *betweenAPI) (remove func()) {
	t.Helper()
	socket := filepath.Join(h.srv.store.Dir(id), apiSocket)
	vmm := socket + ".vmm"
	if err := os.Rename(socket, vmm); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go b.serve(c, vmm)
		}
	}()
	return func() {
		t.Helper()
		_ = l.Close()
		if err := os.Rename(vmm, socket); err != nil {
			t.Fatal(err)
		}
	}
}

func (b *betweenAPI) serve(daemon net.Conn, socket string) {
	defer func() { _ = daemon.Close() }()
	// A tap comes as a descriptor beside the request.
	from := &rightsConn{UnixConn: daemon.(*net.UnixConn)}
	defer func() { _ = from.close() }()
	req, err := http.ReadRequest(bufio.NewReader(from))
	if err != nil {
		return
	}
	endpoint := filepath.Base(req.URL.Path)
	if b.request != nil && !b.request(endpoint) {
		return
	}
	vmm, err := net.Dial("unix", socket)
	if err != nil {
		return
	}
	defer func() { _ = vmm.Close() }()
	// The VMM sees it when the daemon is gone.
	go func() { _, _ = daemon.Read(make([]byte, 1)); _ = vmm.Close() }()
	var out bytes.Buffer
	if err := req.Write(&out); err != nil {
		return
	}
	if _, _, err := vmm.(*net.UnixConn).WriteMsgUnix(out.Bytes(), from.rights(), nil); err != nil {
		return
	}
	resp, err := http.ReadResponse(bufio.NewReader(vmm), req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if b.answer != nil && !b.answer(endpoint) {
		return
	}
	if b.change != nil {
		b.change(endpoint, resp)
	}
	_ = resp.Write(daemon)
}

// rightsConn keeps the descriptors that come with what is read.
type rightsConn struct {
	*net.UnixConn
	fds []int
}

func (c *rightsConn) Read(p []byte) (int, error) {
	oob := make([]byte, 1024)
	n, oobn, _, _, err := c.ReadMsgUnix(p, oob)
	if err == nil && n == 0 && len(p) > 0 {
		err = io.EOF
	}
	if msgs, perr := unix.ParseSocketControlMessage(oob[:oobn]); perr == nil {
		for _, m := range msgs {
			if fds, rerr := unix.ParseUnixRights(&m); rerr == nil {
				c.fds = append(c.fds, fds...)
			}
		}
	}
	return n, err
}

func (c *rightsConn) rights() []byte {
	if len(c.fds) == 0 {
		return nil
	}
	return unix.UnixRights(c.fds...)
}

func (c *rightsConn) close() error {
	var errs []error
	for _, fd := range c.fds {
		errs = append(errs, unix.Close(fd))
	}
	return errors.Join(errs...)
}

// firmwareVM is a running machine of the firmware alone, which never ejects a device.
func (h *host) firmwareVM(t *testing.T) *machinev1alpha1.MachineRef {
	t.Helper()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	return r
}

// guestVM is a running machine with a guest, which ejects devices.
func (h *host) guestVM(t *testing.T) (*machinev1alpha1.MachineRef, guest) {
	t.Helper()
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec("", guestVolume(t)))
	con := h.serial(t, r.Id)
	con.WaitFor(t, "ECTOBASE-PWRBTN", 60*time.Second)
	return r, con
}

func dataDisk(t *testing.T, name string) *machinev1alpha1.Volume {
	t.Helper()
	v := fileDisk(t, name, 16<<20)
	v.AttachmentId, v.Serial = unique("va"), unique("serial")
	return v
}

func (h *host) attach(ctx context.Context, r *machinev1alpha1.MachineRef, v *machinev1alpha1.Volume, order uint64) error {
	_, err := h.srv.AttachVolume(ctx, &machinev1alpha1.AttachVolumeRequest{Ref: r, Volume: v, Order: order})
	return err
}

func (h *host) detach(ctx context.Context, r *machinev1alpha1.MachineRef, v *machinev1alpha1.Volume, order uint64) error {
	_, err := h.srv.DetachVolume(ctx, &machinev1alpha1.DetachVolumeRequest{Ref: r, Name: v.GetName(), AttachmentId: v.GetAttachmentId(), Order: order})
	return err
}

// detached repeats DetachVolume until it is OK.
func (h *host) detached(t *testing.T, r *machinev1alpha1.MachineRef, v *machinev1alpha1.Volume) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := h.detach(t.Context(), r, v, order())
		if err == nil {
			return
		}
		if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
			t.Fatalf("DetachVolume of %s: %v", v.GetName(), err)
		}
	}
}

// vmmDisks are the ids of the volumes that machine id's VMM has.
func (h *host) vmmDisks(t *testing.T, id string) []string {
	t.Helper()
	info, err := h.srv.client(id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range info.Config.Disks {
		if d.ID != configDiskID {
			ids = append(ids, d.ID)
		}
	}
	return ids
}

func (h *host) record(t *testing.T, id string) *vmstate.Record {
	t.Helper()
	rec, err := h.srv.store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// settled fails the test unless the VMM of r's machine and the record have the volumes
// want, and nothing of a plug or an unplug is left in the record.
func (h *host) settled(t *testing.T, r *machinev1alpha1.MachineRef, want ...*machinev1alpha1.Volume) {
	t.Helper()
	rec := h.record(t, r.Id)
	s, err := rec.MachineSpec()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, v := range want {
		ids = append(ids, volumeID(v.GetName()))
		if i := slices.IndexFunc(s.GetVolumes(), func(o *machinev1alpha1.Volume) bool { return proto.Equal(o, v) }); i < 0 {
			t.Errorf("the record has the volumes %v, want %v", s.GetVolumes(), v)
		}
		if _, ok := rec.Disks[volumeID(v.GetName())]; !ok {
			t.Errorf("the record does not say how the VMM opened %s: %v", v.GetName(), rec.Disks)
		}
	}
	if got := h.vmmDisks(t, r.Id); !slices.Equal(got, ids) {
		t.Errorf("the VMM has the disks %v, want %v", got, ids)
	}
	if len(s.GetVolumes()) != len(want) || len(rec.Disks) != len(want) || len(rec.Attaching) != 0 || len(rec.Detaching) != 0 {
		t.Errorf("the record has %d volumes, disks %v, attaching %v, detaching %v, want %d volumes and nothing under way",
			len(s.GetVolumes()), rec.Disks, rec.Attaching, rec.Detaching, len(want))
	}
}

// step is a point at which the daemon dies: at the nth request to an endpoint of the VMM.
type step struct {
	name, endpoint string
	nth            int32
	// answered: once the VMM has carried it out, else before the VMM gets it.
	answered bool
}

// killedAt makes the call, which the daemon dies in at the given step, and starts the next
// daemon on what is on disk.
func (h *host) killedAt(t *testing.T, id string, at step, call func(ctx context.Context) error) {
	t.Helper()
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	var n atomic.Int32
	reached := func(answered bool) func(string) bool {
		return func(endpoint string) bool {
			if ctx.Err() == nil && (endpoint != at.endpoint || answered != at.answered || n.Add(1) != at.nth) {
				return true
			}
			// Its context first: a process that is gone does nothing about an error.
			kill()
			return false
		}
	}
	remove := h.between(t, id, &betweenAPI{request: reached(false), answer: reached(true)})
	err := call(ctx)
	if ctx.Err() == nil {
		t.Fatalf("the call ended before %s: %v", at.name, err)
	}
	if err == nil {
		t.Fatalf("a call whose daemon died at %s is OK", at.name)
	}
	remove()
	h.restart(t)
}

// TestTheDaemonDiesWhileItPlugsADisk: whatever the daemon had done of an AttachVolume when it
// died, a repeat plugs the disk once, a DetachVolume takes it out of the VMM, and then the
// first call is refused.
func TestTheDaemonDiesWhileItPlugsADisk(t *testing.T) {
	h := newHost(t, nil)
	r, _ := h.guestVM(t)
	root := h.record(t, r.Id)
	rootSpec, err := root.MachineSpec()
	if err != nil {
		t.Fatal(err)
	}
	boot := rootSpec.GetVolumes()[0]
	for _, at := range []step{
		{"the look at the VMM", "vm.info", 1, false},
		{"the plug, before the VMM gets it", "vm.add-disk", 1, false},
		{"the plug, once the VMM has the disk", "vm.add-disk", 1, true},
	} {
		plugged := at.answered
		dies := func(t *testing.T) (*machinev1alpha1.Volume, uint64) {
			t.Helper()
			v, first := dataDisk(t, "data"), order()
			h.killedAt(t, r.Id, at, func(ctx context.Context) error { return h.attach(ctx, r, v, first) })
			if got := slices.Contains(h.vmmDisks(t, r.Id), "vol-data"); got != plugged {
				t.Fatalf("the VMM has the disk: %v, want %v", got, plugged)
			}
			return v, first
		}
		late := func(t *testing.T, v *machinev1alpha1.Volume, first uint64) {
			t.Helper()
			if err := h.attach(t.Context(), r, v, first); status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" {
				t.Errorf("the first AttachVolume, late: %v, want FAILED_PRECONDITION without a reason", err)
			}
			h.settled(t, r, boot)
		}
		t.Run(at.name+", then a repeat", func(t *testing.T) {
			v, first := dies(t)
			for range 2 {
				if err := h.attach(t.Context(), r, v, order()); err != nil {
					t.Fatalf("the repeat: %v", err)
				}
				h.settled(t, r, boot, v)
			}
			h.detached(t, r, v)
			late(t, v, first)
		})
		t.Run(at.name+", then a DetachVolume", func(t *testing.T) {
			v, first := dies(t)
			h.detached(t, r, v)
			late(t, v, first)
		})
	}
}

// TestTheDaemonDiesWhileTheVMMPlugsADisk: the VMM is still opening the disk when the next
// daemon is asked. Its answer waits for the VMM, and is right.
func TestTheDaemonDiesWhileTheVMMPlugsADisk(t *testing.T) {
	h := newHost(t, nil)
	r := h.firmwareVM(t)
	for _, repeat := range []bool{true, false} {
		t.Run(fmt.Sprintf("a repeat %v", repeat), func(t *testing.T) {
			v := dataDisk(t, fmt.Sprintf("data-%v", repeat))
			before := h.vmmDisks(t, r.Id)
			opening, release := chtest.HoldOpen(t, v.GetDevice().GetBlockPath())
			ctx, kill := context.WithCancel(t.Context())
			defer kill()
			first := make(chan error, 1)
			go func() { first <- h.attach(ctx, r, v, order()) }()
			select {
			case <-opening:
			case err := <-first:
				t.Fatalf("AttachVolume before the VMM opened the disk: %v", err)
			case <-time.After(20 * time.Second):
				t.Fatal("the VMM does not open the disk")
			}
			kill()
			if err := <-first; err == nil {
				t.Fatal("the AttachVolume of the daemon that died is OK")
			}
			h.restart(t)
			next := make(chan error, 1)
			go func() {
				if repeat {
					next <- h.attach(t.Context(), r, v, order())
				} else {
					next <- h.detach(t.Context(), r, v, order())
				}
			}()
			select {
			case err := <-next:
				t.Fatalf("answered while the VMM plugs the disk: %v", err)
			case <-time.After(time.Second):
			}
			release()
			err := <-next
			if repeat {
				if err != nil {
					t.Fatalf("the repeat: %v", err)
				}
				if got := h.vmmDisks(t, r.Id); !slices.Equal(got, append(before, volumeID(v.GetName()))) {
					t.Fatalf("the VMM has the disks %v", got)
				}
				return
			}
			// The firmware never ejects it.
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("DetachVolume of a disk that the VMM has: %v, want UNAVAILABLE", err)
			}
			assertPlugged(t, h, r.Id, volumeID(v.GetName()))
		})
	}
}

// TestTheDaemonDiesWhileItUnplugsADisk: whatever it had done, no AttachVolume from before the
// DetachVolume is taken any more, and a repeat unplugs the disk.
func TestTheDaemonDiesWhileItUnplugsADisk(t *testing.T) {
	h := newHost(t, nil)
	r, _ := h.guestVM(t)
	s, err := h.record(t, r.Id).MachineSpec()
	if err != nil {
		t.Fatal(err)
	}
	boot := s.GetVolumes()[0]
	for _, at := range []step{
		{"the look at the VMM", "vm.info", 1, false},
		{"the unplug, before the VMM gets it", "vm.remove-device", 1, false},
		{"the unplug, once the VMM asked the guest", "vm.remove-device", 1, true},
		{"the second look at the VMM", "vm.info", 2, true},
	} {
		t.Run(at.name, func(t *testing.T) {
			v, first, again := dataDisk(t, "data"), order(), order()
			if err := h.attach(t.Context(), r, v, again); err != nil {
				t.Fatal(err)
			}
			unplug := order()
			h.killedAt(t, r.Id, at, func(ctx context.Context) error { return h.detach(ctx, r, v, unplug) })
			for _, o := range []uint64{first, again} {
				if err := h.attach(t.Context(), r, v, o); status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("an AttachVolume from before the DetachVolume: %v, want FAILED_PRECONDITION", err)
				}
			}
			if got := h.record(t, r.Id).VolumeOrder; got != unplug {
				t.Fatalf("the record has the order %d, want %d", got, unplug)
			}
			h.detached(t, r, v)
			h.settled(t, r, boot)
			// And it comes back with a new order.
			if err := h.attach(t.Context(), r, v, order()); err != nil {
				t.Fatal(err)
			}
			h.settled(t, r, boot, v)
			h.detached(t, r, v)
		})
	}
}

// TestDetachOfADiskThatOnlyTheVMMHas: the record of a plug whose daemon died names its
// attachment. Only a DetachVolume of that one, or by the name alone, takes the disk out, and
// it is OK only once the VMM has it no more.
func TestDetachOfADiskThatOnlyTheVMMHas(t *testing.T) {
	h := newHost(t, nil)
	r := h.firmwareVM(t)
	v := dataDisk(t, "data")
	h.killedAt(t, r.Id, step{"the plug", "vm.add-disk", 1, true}, func(ctx context.Context) error { return h.attach(ctx, r, v, order()) })
	other := proto.CloneOf(v)
	other.AttachmentId = "va-other"
	if err := h.detach(t.Context(), r, other, order()); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("DetachVolume of another attachment: %v, want CONFLICT", err)
	}
	if err := h.attach(t.Context(), r, other, order()); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("AttachVolume of another attachment: %v, want CONFLICT", err)
	}
	other.AttachmentId = ""
	for _, o := range []*machinev1alpha1.Volume{v, other} {
		if err := h.detach(t.Context(), r, o, order()); status.Code(err) != codes.Unavailable {
			t.Fatalf("DetachVolume of a disk that the guest keeps: %v, want UNAVAILABLE", err)
		}
	}
	assertPlugged(t, h, r.Id, "vol-data")
	if err := h.attach(t.Context(), r, v, order()); status.Code(err) != codes.Unavailable {
		t.Fatalf("AttachVolume while the disk is being removed: %v, want UNAVAILABLE", err)
	}
	// Off, the VMM lets go at once.
	if _, err := h.srv.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if err := h.detach(t.Context(), r, v, order()); err != nil {
		t.Fatal(err)
	}
	assertUnplugged(t, h, r.Id, "vol-data")
	h.settled(t, r)
	if left, _ := filepath.Glob(filepath.Join(h.srv.store.Dir(r.Id), "vol-*")); len(left) != 0 {
		t.Errorf("files are left: %v", left)
	}
}

// TestADiskOfAMachineWhoseCreationIsNotOnRecord: the daemon died between the VM's creation and
// its record. The VMM has the machine's disks, and a DetachVolume takes one out of it.
func TestADiskOfAMachineWhoseCreationIsNotOnRecord(t *testing.T) {
	h := newHost(t, nil)
	r, s := ref(unique("m"), unique("machine"), 1), spec("")
	s.Power = machinev1alpha1.Power_POWER_OFF
	h.create(t, r, active, s)
	v, w := dataDisk(t, "data"), dataDisk(t, "more")
	if err := h.attach(t.Context(), r, v, order()); err != nil {
		t.Fatal(err)
	}
	rec := h.record(t, r.Id)
	rec.Created = false
	if err := h.srv.store.Save(rec); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	if err := h.attach(t.Context(), r, w, order()); err != nil {
		t.Fatal(err)
	}
	if err := h.detach(t.Context(), r, v, order()); err != nil {
		t.Fatal(err)
	}
	h.settled(t, r, w)
}

// TestADiskThatOnlyTheVMMHasCountsForDurableWrites: also after the machine was powered off
// and on, which records anew how each disk is opened.
func TestADiskThatOnlyTheVMMHasCountsForDurableWrites(t *testing.T) {
	h := newHost(t, nil)
	r := h.firmwareVM(t)
	h.killedAt(t, r.Id, step{"the plug", "vm.add-disk", 1, true}, func(ctx context.Context) error { return h.attach(ctx, r, dataDisk(t, "data"), order()) })
	for _, p := range []machinev1alpha1.Power{machinev1alpha1.Power_POWER_OFF, machinev1alpha1.Power_POWER_ON} {
		if _, err := h.srv.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: p}); err != nil {
			t.Fatal(err)
		}
		want := machinev1alpha1.MachineState_MACHINE_STATE_RUNNING
		if p == machinev1alpha1.Power_POWER_OFF {
			want = machinev1alpha1.MachineState_MACHINE_STATE_STOPPED
		}
		h.wait(t, r.Id, want.String(), isState(want))
	}
	assertPlugged(t, h, r.Id, "vol-data")
	rec := h.record(t, r.Id)
	s, err := rec.MachineSpec()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.Disks["vol-data"]; !ok || durableWrites(rec, s) {
		t.Fatalf("the record's disks are %v, and durable writes %v, want the disk on a file counted", rec.Disks, durableWrites(rec, s))
	}
}

// TestAnErrorOfThePlug: what vm.add-disk answers does not say whether the disk is in. The
// VMM does.
func TestAnErrorOfThePlug(t *testing.T) {
	h := newHost(t, nil)
	r := h.firmwareVM(t)
	fail := func(endpoint string, resp *http.Response) {
		if endpoint == "vm.add-disk" {
			resp.StatusCode, resp.Status = http.StatusInternalServerError, "500 Internal Server Error"
		}
	}
	in := dataDisk(t, "in")
	remove := h.between(t, r.Id, &betweenAPI{change: fail})
	err := h.attach(t.Context(), r, in, order())
	remove()
	if err != nil {
		t.Fatalf("AttachVolume whose vm.add-disk failed with the disk in: %v, want OK", err)
	}
	h.settled(t, r, in)

	// Refused: the file is not there.
	out := dataDisk(t, "out")
	if err := os.Remove(out.GetDevice().GetBlockPath()); err != nil {
		t.Fatal(err)
	}
	if err := h.attach(t.Context(), r, out, order()); status.Code(err) != codes.Unavailable {
		t.Fatalf("AttachVolume of a disk that the VMM cannot open: %v, want UNAVAILABLE", err)
	}
	h.settled(t, r, in)

	// The VMM does not say: whose disk it would be stays on record.
	v := dataDisk(t, "unknown")
	var asked atomic.Int32
	remove = h.between(t, r.Id, &betweenAPI{
		change:  fail,
		request: func(endpoint string) bool { return endpoint != "vm.info" || asked.Add(1) == 1 },
	})
	err = h.attach(t.Context(), r, v, order())
	remove()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("AttachVolume without a word of the VMM: %v, want UNAVAILABLE", err)
	}
	if got := h.record(t, r.Id).Attaching["vol-unknown"]; got != v.GetAttachmentId() {
		t.Fatalf("the record says %q is being attached, want %s", got, v.GetAttachmentId())
	}
	if err := h.attach(t.Context(), r, v, order()); err != nil {
		t.Fatal(err)
	}
	h.settled(t, r, in, v)
}

// TestNoFreeSlot: volumes and interfaces share the VMM's slots. One more than fit is
// INSUFFICIENT_CAPACITY, by a count that agrees with the VMM's own, whether the machine runs,
// is off, or has no VMM.
func TestNoFreeSlot(t *testing.T) {
	h := newHost(t, nil)
	ctx := t.Context()
	attachNet := func(r *machinev1alpha1.MachineRef, name string) error {
		i := tapInterface(name)
		i.AttachmentId = unique("nic")
		_, err := h.client.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: i})
		return err
	}
	full := func(t *testing.T, r *machinev1alpha1.MachineRef, name string) {
		t.Helper()
		for what, err := range map[string]error{"AttachVolume": h.attach(ctx, r, dataDisk(t, name), order()), "AttachInterface": attachNet(r, name)} {
			if status.Code(err) != codes.ResourceExhausted || eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
				t.Fatalf("%s without a free slot: %v, want INSUFFICIENT_CAPACITY", what, err)
			}
		}
		if got := h.record(t, r.Id).Attaching; len(got) != 0 {
			t.Fatalf("the record says %v is being attached", got)
		}
	}
	fill := func(t *testing.T, r *machinev1alpha1.MachineRef) *machinev1alpha1.Volume {
		t.Helper()
		if err := attachNet(r, "eth0"); err != nil {
			t.Fatal(err)
		}
		var last *machinev1alpha1.Volume
		for i := range maxDevices - 1 {
			last = dataDisk(t, fmt.Sprintf("data%d", i))
			if err := h.attach(ctx, r, last, order()); err != nil {
				t.Fatalf("volume %d and an interface, of %d devices: %v", i+1, maxDevices, err)
			}
		}
		full(t, r, "more")
		if err := h.attach(ctx, r, last, order()); err != nil {
			t.Fatalf("a repeat for the last volume that fits: %v", err)
		}
		return last
	}
	// The VMM itself has no room for one more.
	vmmFull := func(t *testing.T, r *machinev1alpha1.MachineRef) {
		t.Helper()
		v := dataDisk(t, "beyond")
		if err := h.srv.prepareVolume(r.Id, v); err != nil {
			t.Fatal(err)
		}
		if err := h.srv.client(r.Id).AddDisk(ctx, diskConfig(v)); err == nil || !strings.Contains(err.Error(), "slot") {
			t.Fatalf("vm.add-disk past the limit: %v, want a refusal for want of a slot", err)
		}
	}
	power := func(t *testing.T, r *machinev1alpha1.MachineRef, p machinev1alpha1.Power, want machinev1alpha1.MachineState) {
		t.Helper()
		if _, err := h.client.UpdatePower(ctx, &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: p}); err != nil {
			t.Fatal(err)
		}
		h.wait(t, r.Id, want.String(), isState(want))
	}
	const off, on = machinev1alpha1.Power_POWER_OFF, machinev1alpha1.Power_POWER_ON
	const stopped, running = machinev1alpha1.MachineState_MACHINE_STATE_STOPPED, machinev1alpha1.MachineState_MACHINE_STATE_RUNNING

	t.Run("plugged while it runs", func(t *testing.T) {
		r := h.firmwareVM(t)
		last := fill(t, r)
		vmmFull(t, r)
		// The slot of a disk that the guest keeps is taken.
		if err := h.detach(ctx, r, last, order()); status.Code(err) != codes.Unavailable {
			t.Fatalf("DetachVolume: %v, want UNAVAILABLE", err)
		}
		full(t, r, "more")
		power(t, r, off, stopped)
		h.detached(t, r, last)
		if err := h.attach(ctx, r, dataDisk(t, "more"), order()); err != nil {
			t.Fatalf("AttachVolume into the slot that is free again: %v", err)
		}
		full(t, r, "again")
	})
	t.Run("plugged while it is off", func(t *testing.T) {
		r := h.firmwareVM(t)
		power(t, r, off, stopped)
		fill(t, r)
		// All of them fit.
		power(t, r, on, running)
		full(t, r, "more")
		vmmFull(t, r)
	})
	t.Run("without a VMM", func(t *testing.T) {
		r := h.firmwareVM(t)
		if err := h.cfg.Launcher.Kill(ctx, r.Id); err != nil {
			t.Fatal(err)
		}
		fill(t, r)
	})
}

// TestTheGuestSeesTheSerialNumber: of a disk that was there at the boot and of one that was
// plugged, after a live move, a restart of the daemon, and a power cycle. One without a number has what cloud-hypervisor makes from the host's device.
func TestTheGuestSeesTheSerialNumber(t *testing.T) {
	s := counterSpec(t, 256<<20)
	s.Volumes[0].Serial = "0b9d2a4e-6c1f-4f57-9"
	p := newPair(t, s)
	h, r := p.src, p.sref
	serials := func(g guest) string {
		t.Helper()
		var out []string
		for line := range strings.Lines(guestRun(t, g, "for d in /sys/block/vd*; do echo \"$(basename $d) = $(cat $d/serial)\"; done")) {
			if f := strings.Fields(line); len(f) > 1 && strings.HasPrefix(f[0], "vd") && f[1] == "=" {
				out = append(out, strings.Join(f, " "))
			}
		}
		return strings.Join(out, ", ")
	}
	con := h.console(t, r)
	con.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED 0", 60*time.Second)
	boot := serials(con)
	if !strings.HasPrefix(boot, "vda = 0b9d2a4e-6c1f-4f57-9, vdb = ") {
		t.Fatalf("the guest sees %q, want the boot volume's number at vda, and a config disk", boot)
	}
	h.restart(t)
	endpoint := p.prepare(t)
	p.migrate(t, endpoint)
	if st := p.outcome(t); st.GetPhase() != machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED {
		t.Fatalf("migration %v", st)
	}
	p.receivedAtTarget(t)
	con = p.promote(t)
	if got := serials(con); got[:29] != boot[:29] {
		t.Fatalf("after the live move the guest sees %q, before %q", got, boot)
	}
	h, r = p.dst, p.dref
	plugged := fileDisk(t, "data", 16<<20)
	plugged.AttachmentId, plugged.Serial = "va-data", "3829fff8-6ede-4146-a"
	bare := fileDisk(t, "bare", 16<<20)
	for _, v := range []*machinev1alpha1.Volume{plugged, bare} {
		if err := h.attach(t.Context(), r, v, order()); err != nil {
			t.Fatal(err)
		}
	}
	guestHas(t, con, "ls /sys/block", "vdd")
	all := serials(con)
	if !strings.Contains(all, "vda = 0b9d2a4e-6c1f-4f57-9,") || !strings.Contains(all, "vdc = 3829fff8-6ede-4146-a,") {
		t.Fatalf("the guest sees %q, want the numbers of root and data", all)
	}
	for _, what := range []string{"a restart of the daemon", "a power cycle"} {
		if what == "a power cycle" {
			if _, err := h.srv.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
				t.Fatal(err)
			}
			h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
			if _, err := h.srv.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_ON}); err != nil {
				t.Fatal(err)
			}
			con = h.console(t, r)
			con.WaitFor(t, "ECTOBASE-COUNTER-VERIFIED", 60*time.Second)
		} else {
			h.restart(t)
			con = h.console(t, r)
		}
		if got := serials(con); got != all {
			t.Fatalf("after %s the guest sees %q, before %q", what, got, all)
		}
		// The comparison with what the VMM has stays right.
		for _, v := range []*machinev1alpha1.Volume{plugged, bare} {
			if err := h.attach(t.Context(), r, v, order()); err != nil {
				t.Fatalf("a repeated AttachVolume of %s after %s: %v", v.GetName(), what, err)
			}
		}
	}
}
