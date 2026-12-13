// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// A VM created before the firmware link boots its firmware from the
// absolute path in its VM config, which the link does not change: adopt's
// checkFirmware warns of it, saying whether the path still exists. A VM
// that boots firmware.fd, or a VMM without a VM, gets no warning.
func TestCheckFirmwareWarnsOfAnAbsolutePath(t *testing.T) {
	existing := filepath.Join(t.TempDir(), "CLOUDHV.fd")
	if err := os.WriteFile(existing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what string
		vmm  fakeVMM
		want []string // in the warning; nil: no warning
	}{
		{"an absolute path that exists", fakeVMM{state: "Running", firmware: existing}, []string{existing, "exists=true"}},
		{"an absolute path that is gone", fakeVMM{state: "Running", firmware: "/nix/store/gone/CLOUDHV.fd"}, []string{"/nix/store/gone/CLOUDHV.fd", "exists=false"}},
		{"the link", fakeVMM{state: "Running", firmware: firmwareFile}, nil},
		{"no VM", fakeVMM{}, nil},
	} {
		t.Run(c.what, func(t *testing.T) {
			store, err := vmstate.Open(chtest.ShortDir(t, "fw-"))
			if err != nil {
				t.Fatal(err)
			}
			logs := &logBuffer{}
			s := &Server{cfg: Config{}.withDefaults(), store: store, log: slog.New(slog.NewTextHandler(logs, nil))}
			id := "m-1"
			if err := os.MkdirAll(store.Dir(id), 0o700); err != nil {
				t.Fatal(err)
			}
			vmm := c.vmm
			vmm.serve(t, store.Dir(id))
			s.checkFirmware(t.Context(), id)
			got := logs.String()
			if c.want == nil {
				if strings.Contains(got, "firmware") {
					t.Fatalf("a warning; the log:\n%s", got)
				}
				return
			}
			for _, w := range append(c.want, "level=WARN", "id="+id) {
				if !strings.Contains(got, w) {
					t.Errorf("the log lacks %q:\n%s", w, got)
				}
			}
		})
	}
}

// cloud-hypervisor reports the payload as it was configured, so a VM of
// this version, which boots firmware.fd, gets no warning from
// checkFirmware.
func TestAVMBootsTheFirmwareLink(t *testing.T) {
	h := newHost(t, nil)
	r := ref(unique("m"), unique("machine"), 1)
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	info, err := h.srv.client(r.Id).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Config.Payload.Firmware; got != firmwareFile {
		t.Fatalf("vm.info's payload firmware: %q, want %q", got, firmwareFile)
	}
}
