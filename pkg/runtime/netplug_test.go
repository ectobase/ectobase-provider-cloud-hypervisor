// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func card(name string) *machinev1alpha1.Interface {
	i := tapInterface(name)
	i.AttachmentId = unique("nic")
	return i
}

func (h *host) attachCard(ctx context.Context, r *machinev1alpha1.MachineRef, i *machinev1alpha1.Interface) error {
	_, err := h.srv.AttachInterface(ctx, &machinev1alpha1.AttachInterfaceRequest{Ref: r, Interface: i})
	return err
}

func (h *host) detachCard(ctx context.Context, r *machinev1alpha1.MachineRef, i *machinev1alpha1.Interface) error {
	_, err := h.srv.DetachInterface(ctx, &machinev1alpha1.DetachInterfaceRequest{Ref: r, Name: i.GetName(), AttachmentId: i.GetAttachmentId()})
	return err
}

// detachedCard repeats DetachInterface until it is OK.
func (h *host) detachedCard(t *testing.T, r *machinev1alpha1.MachineRef, i *machinev1alpha1.Interface) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := h.detachCard(t.Context(), r, i)
		if err == nil {
			return
		}
		if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
			t.Fatalf("DetachInterface of %s: %v", i.GetName(), err)
		}
	}
}

// vmmCards are the ids of the interfaces that machine id's VMM has.
func (h *host) vmmCards(t *testing.T, id string) []string {
	t.Helper()
	info, err := h.srv.client(id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, n := range info.Config.Net {
		ids = append(ids, n.ID)
	}
	return ids
}

// settledCards fails the test unless the VMM of r's machine and the record have the interfaces
// want, and nothing of a plug or an unplug is left in the record.
func (h *host) settledCards(t *testing.T, r *machinev1alpha1.MachineRef, want ...*machinev1alpha1.Interface) {
	t.Helper()
	rec := h.record(t, r.Id)
	s, err := rec.MachineSpec()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, w := range want {
		ids = append(ids, interfaceID(w.GetName()))
		if !slices.ContainsFunc(s.GetInterfaces(), func(o *machinev1alpha1.Interface) bool { return proto.Equal(o, w) }) {
			t.Errorf("the record has the interfaces %v, want %v", s.GetInterfaces(), w)
		}
	}
	if got := h.vmmCards(t, r.Id); !slices.Equal(got, ids) {
		t.Errorf("the VMM has the interfaces %v, want %v", got, ids)
	}
	if len(s.GetInterfaces()) != len(want) || len(rec.Attaching) != 0 || len(rec.Detaching) != 0 {
		t.Errorf("the record has the interfaces %v, attaching %v, detaching %v, want %d and nothing under way", s.GetInterfaces(), rec.Attaching, rec.Detaching, len(want))
	}
}

// TestTheDaemonDiesWhileItPlugsACard: whatever the daemon had done of an AttachInterface when it
// died, a repeat plugs the card once, a DetachInterface takes it out of the VMM, and then that
// attachment is never taken again. Another one of the same name is.
func TestTheDaemonDiesWhileItPlugsACard(t *testing.T) {
	h := newHost(t, nil)
	r, _ := h.guestVM(t)
	for _, at := range []step{
		{"the look at the VMM", "vm.info", 1, false},
		{"the plug, before the VMM gets it", "vm.add-net", 1, false},
		{"the plug, once the VMM has the card", "vm.add-net", 1, true},
	} {
		dies := func(t *testing.T) *machinev1alpha1.Interface {
			t.Helper()
			i := card("eth1")
			h.killedAt(t, r.Id, at, func(ctx context.Context) error { return h.attachCard(ctx, r, i) })
			if got := slices.Contains(h.vmmCards(t, r.Id), interfaceID("eth1")); got != at.answered {
				t.Fatalf("the VMM has the card: %v, want %v", got, at.answered)
			}
			return i
		}
		late := func(t *testing.T, i *machinev1alpha1.Interface) {
			t.Helper()
			for range 2 {
				if err := h.attachCard(t.Context(), r, i); status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" {
					t.Errorf("the first AttachInterface, late: %v, want FAILED_PRECONDITION without a reason", err)
				}
				h.settledCards(t, r)
				h.restart(t)
			}
		}
		t.Run(at.name+", then a repeat", func(t *testing.T) {
			i := dies(t)
			for range 2 {
				if err := h.attachCard(t.Context(), r, i); err != nil {
					t.Fatalf("the repeat: %v", err)
				}
				h.settledCards(t, r, i)
			}
			h.detachedCard(t, r, i)
			late(t, i)
		})
		t.Run(at.name+", then a DetachInterface", func(t *testing.T) {
			i := dies(t)
			h.detachedCard(t, r, i)
			late(t, i)
			next := card("eth1")
			if err := h.attachCard(t.Context(), r, next); err != nil {
				t.Fatalf("AttachInterface of the next attachment: %v", err)
			}
			h.settledCards(t, r, next)
			h.detachedCard(t, r, next)
		})
	}
}

// TestDetachOfACardThatOnlyTheVMMHas: only a DetachInterface of its own attachment takes it out,
// and not before the guest lets go.
func TestDetachOfACardThatOnlyTheVMMHas(t *testing.T) {
	h := newHost(t, nil)
	r := h.firmwareVM(t)
	i := card("eth1")
	h.killedAt(t, r.Id, step{"the plug", "vm.add-net", 1, true}, func(ctx context.Context) error { return h.attachCard(ctx, r, i) })
	other := card("eth1")
	if err := h.detachCard(t.Context(), r, other); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("DetachInterface of another attachment: %v, want CONFLICT", err)
	}
	if err := h.detachCard(t.Context(), r, i); status.Code(err) != codes.Unavailable {
		t.Fatalf("DetachInterface of a card that the guest keeps: %v, want UNAVAILABLE", err)
	}
	if err := h.attachCard(t.Context(), r, i); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("AttachInterface of a card that is being removed: %v, want FAILED_PRECONDITION", err)
	}
	// Off, the VMM lets go at once.
	if _, err := h.srv.UpdatePower(t.Context(), &machinev1alpha1.UpdatePowerRequest{Ref: r, Power: machinev1alpha1.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	h.wait(t, r.Id, "STOPPED", isState(machinev1alpha1.MachineState_MACHINE_STATE_STOPPED))
	if err := h.detachCard(t.Context(), r, i); err != nil {
		t.Fatal(err)
	}
	h.settledCards(t, r)
}

// TestAnErrorOfThePlugOfACard: after an error the VMM says whether it has the card.
func TestAnErrorOfThePlugOfACard(t *testing.T) {
	h := newHost(t, nil)
	r := h.firmwareVM(t)
	fail := func(endpoint string, resp *http.Response) {
		if endpoint == "vm.add-net" {
			resp.StatusCode, resp.Status = http.StatusInternalServerError, "500 Internal Server Error"
		}
	}
	in := card("eth1")
	remove := h.between(t, r.Id, &betweenAPI{change: fail})
	err := h.attachCard(t.Context(), r, in)
	remove()
	if err != nil {
		t.Fatalf("AttachInterface whose vm.add-net failed with the card in: %v, want OK", err)
	}
	h.settledCards(t, r, in)

	// The VMM does not say: whose card it would be stays on record.
	i := card("eth2")
	var asked atomic.Int32
	remove = h.between(t, r.Id, &betweenAPI{change: fail, request: func(endpoint string) bool { return endpoint != "vm.info" || asked.Add(1) == 1 }})
	err = h.attachCard(t.Context(), r, i)
	remove()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("AttachInterface without a word of the VMM: %v, want UNAVAILABLE", err)
	}
	if got := h.record(t, r.Id).Attaching[interfaceID("eth2")]; got != i.GetAttachmentId() {
		t.Fatalf("the record says %q is being attached, want %s", got, i.GetAttachmentId())
	}
	if err := h.attachCard(t.Context(), r, i); err != nil {
		t.Fatal(err)
	}
	h.settledCards(t, r, in, i)
}
