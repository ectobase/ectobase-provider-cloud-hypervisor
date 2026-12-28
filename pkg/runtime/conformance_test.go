// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase/eri/conformance"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/eritest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// TestConformance runs core's MachineRuntime suite against two providers
// on this host. Source and Target are distinct hosts (Decision 39): each
// has its own state directory, unit prefix and slice, relay listener and
// relay units, and certificate of the one CA. The machines boot the
// firmware alone (no disk): the power button does nothing there, so
// POWER_OFF stops them after the 3 s graceful timeout, and nothing ejects
// a hot-unplugged device, so a running machine's Detach stays UNAVAILABLE
// (GuestReleasesDevices false: the suite accepts that for its whole
// Eventually bound; TestDetachWaitsForTheGuest covers the eject).
//
// The paused-receive rows read the target VMM's own state: Executes is
// vm.info's Running, Resumes counts the VMM's resumed events after its
// receive finished (each one an effective vm.resume), HangVMM freezes the
// VMM's unit, and CrashPromote ends a Promote where a crash would.
func TestConformance(t *testing.T) {
	ca := certtest.NewCA(t)
	src, dst := newHost(t, ca), newHost(t, ca)
	conformance.MachineRuntime(t, conformance.MachineFixture{
		// The clients outlive a restart of either (liveConn).
		Source: eritest.Dialer(liveConn{src}),
		Target: eritest.Dialer(targetConn{liveConn{dst}, src}),
		HoldCreate: func(_ *testing.T, id string) (<-chan struct{}, func()) {
			c := &heldCreate{id, make(chan struct{}), make(chan struct{})}
			src.held.Store(id, c)
			return c.arrived, sync.OnceFunc(func() { close(c.release) })
		},
		// Restarted under the whole test: a row's cleanups would stop it.
		Restart:       func(*testing.T) { src.restart(t) },
		RestartTarget: func(*testing.T) { dst.restart(t) },
		LoseExecution: func(t *testing.T, id string) {
			if err := dst.cfg.Launcher.Kill(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		},
		Executes: func(t *testing.T, id string) bool {
			info, err := dst.srv.client(id).Info(t.Context())
			return err == nil && info.State == chapi.StateRunning
		},
		Resumes: func(t *testing.T, id string) int {
			return resumesAfterReceive(t, filepath.Join(dst.cfg.StateDir, "vm", id, eventsFile))
		},
		CrashPromote: func(t *testing.T, id string, afterResume bool) {
			var once sync.Once
			dst.srv.promoteHook = func(got string, resumed bool) error {
				crashed := false
				if got == id && resumed == afterResume {
					once.Do(func() { crashed = true })
				}
				if crashed {
					return errors.New("the provider crashed (CrashPromote)")
				}
				return nil
			}
		},
		HangVMM: func(t *testing.T, id string, hang bool) {
			ctl, err := launcher.NewControl(t.Context(), dst.cfg.Launcher.Ref(id))
			if err != nil {
				t.Fatal(err)
			}
			defer ctl.Close()
			op := ctl.Thaw
			if hang {
				op = ctl.Freeze
			}
			if err := op(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		ConsoleSpec: func(t *testing.T) *machinev1alpha1.MachineSpec {
			return spec("#cloud-config\n# ectobase-echo\n", guestVolume(t))
		},
		NewInterface: func(t *testing.T, name string) *machinev1alpha1.Interface {
			return tapInterface(name)
		},
		NewVolume: func(t *testing.T, name string) *machinev1alpha1.Volume {
			return fileDisk(t, name, 1<<20)
		},
		// The VMM's own word (vm.info).
		Disks: func(t *testing.T, id string) map[string]string {
			info, err := src.srv.client(id).Info(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			disks := map[string]string{}
			for dev := range info.DeviceTree {
				if name, ok := strings.CutPrefix(dev, volumeID("")); ok {
					disks[name] = ""
				}
			}
			for _, d := range info.Config.Disks {
				if name, ok := strings.CutPrefix(d.ID, volumeID("")); ok {
					disks[name] = d.Serial
				}
			}
			return disks
		},
		PlugUnrecorded: func(t *testing.T, id string, v *machinev1alpha1.Volume) {
			defer src.srv.lock(id)()
			rec, err := src.srv.store.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(src.srv.prepareVolume(id, v), src.srv.plugDisk(t.Context(), src.srv.client(id), rec, v)); err != nil {
				t.Fatal(err)
			}
		},
		VolumeSlots:      maxDevices,
		Eventually:       60 * time.Second,
		MigrationTimeout: 2 * time.Minute,
	})
}

// targetConn is the conformance suite's connection to the target host. A
// PrepareMigration that succeeded returns once the guest it is for has run
// the source's MinUptime: every migration of the suite is prepared after its
// source runs and before its Migrate, so no Migrate is refused as too early,
// the ones that race a CancelMigration included. Every answer, of either
// host, reaches the suite as it is.
type targetConn struct {
	liveConn
	src *host
}

func (c targetConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if err := c.liveConn.Invoke(ctx, method, args, reply, opts...); err != nil || method != machinev1alpha1.MachineRuntime_PrepareMigration_FullMethodName {
		return err
	}
	machines, err := c.src.client.ListMachines(ctx, &machinev1alpha1.ListMachinesRequest{})
	if err != nil {
		return fmt.Errorf("the fixture: listing the source's machines: %w", err)
	}
	mid := args.(*machinev1alpha1.PrepareMigrationRequest).GetRef().GetMachineId()
	for _, m := range machines.GetMachines() {
		if m.GetRef().GetMachineId() != mid || m.GetState() != machinev1alpha1.MachineState_MACHINE_STATE_RUNNING {
			continue
		}
		if err := c.src.awaitMinUptime(ctx, m.GetRef().GetId()); err != nil {
			return fmt.Errorf("the fixture: waiting for the source's guest: %w", err)
		}
	}
	return nil
}

// resumesAfterReceive counts the resumed events of a VMM's event monitor
// after its receive finished: the effective resumes of the received
// guest.
func resumesAfterReceive(t *testing.T, path string) int {
	t.Helper()
	events, err := chapi.ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	n, received := 0, false
	for _, e := range events {
		switch {
		case e.Event == chapi.EventMigrationReceiveFinished:
			received = true
		case received && e.Event == "resumed":
			n++
		}
	}
	return n
}
