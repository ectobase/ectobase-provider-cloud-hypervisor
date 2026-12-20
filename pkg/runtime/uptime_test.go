// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// ev is an event at ms milliseconds on the VMM's monitor clock.
func ev(name string, ms int) chapi.Event {
	d := time.Duration(ms) * time.Millisecond
	return chapi.Event{Source: "vm", Event: name, Timestamp: chapi.Timestamp{Secs: uint64(d / time.Second), Nanos: uint32(d % time.Second)}}
}

// TestGuestUptime checks the lower bound of a guest's time since its latest
// start: from the latest start event, on the monitor clock's origin bounded
// from above by the server's own observations and by the events it read.
func TestGuestUptime(t *testing.T) {
	t0 := time.Now()
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	boot := []chapi.Event{ev("starting", 0), ev("started", 1), ev("booting", 300), ev("booted", 310), ev("activated", 500)}
	for _, tt := range []struct {
		name   string
		origin time.Time
		known  bool
		events []chapi.Event
		read   time.Time
		now    time.Time
		want   time.Duration
		// wantOrigin is the origin bound after the events.
		wantOrigin time.Time
	}{
		{
			// The VMM answered a ping at 50 ms: its monitor started by then.
			name: "boot", origin: at(50), known: true, events: boot, read: at(2000), now: at(2000),
			want: 2000*time.Millisecond - 360*time.Millisecond, wantOrigin: at(50),
		},
		{
			// A reboot restarts the window.
			name: "reboot", origin: at(50), known: true,
			events: append(boot[:len(boot):len(boot)], ev("rebooting", 9000), ev("rebooted", 9020)),
			read:   at(10000), now: at(10000),
			want: 10000*time.Millisecond - 9070*time.Millisecond, wantOrigin: at(50),
		},
		{
			name: "a reboot in progress", origin: at(50), known: true,
			events: append(boot[:len(boot):len(boot)], ev("rebooting", 9000)),
			read:   at(10000), now: at(10000), want: 0, wantOrigin: at(50),
		},
		{
			// A restarted server knows no origin: the latest event bounds it,
			// so the window restarts from that event (at 500 ms).
			name: "the bound lost", events: boot, read: at(60000), now: at(61000),
			want: 1000*time.Millisecond + 190*time.Millisecond, wantOrigin: at(60000 - 500),
		},
		{
			// An event read earlier than the known bound allows improves it.
			name: "the events improve the bound", origin: at(400), known: true, events: boot, read: at(600), now: at(1000),
			want: 1000*time.Millisecond - 100*time.Millisecond - 310*time.Millisecond, wantOrigin: at(100),
		},
		{
			// A guest that arrived by a live migration counts from its arrival.
			name: "received", origin: at(0), known: true,
			events: []chapi.Event{ev("starting", 0), ev("migration-receive-started", 100), ev(chapi.EventMigrationReceiveFinished, 3000), ev("resumed", 3010)},
			read:   at(5000), now: at(5000), want: 2000 * time.Millisecond, wantOrigin: at(0),
		},
		{
			// No start event: the latest event counts as the start.
			name: "no start", origin: at(0), known: true, events: []chapi.Event{ev("starting", 0), ev("started", 20)},
			read: at(1000), now: at(1000), want: 980 * time.Millisecond, wantOrigin: at(0),
		},
		{
			name: "no events", read: at(1000), now: at(1000), want: 0, wantOrigin: at(1000),
		},
		{
			// now before the bound's start: never negative.
			name: "clamped", origin: at(1000), known: true, events: boot, read: at(2000), now: at(1100),
			want: 0, wantOrigin: at(1000),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, origin := guestUptime(tt.origin, tt.known, tt.events, tt.read, tt.now)
			if got != tt.want || !origin.Equal(tt.wantOrigin) {
				t.Fatalf("guestUptime: %v, origin %v; want %v, origin %v", got, origin.Sub(t0), tt.want, tt.wantOrigin.Sub(t0))
			}
		})
	}
}

// vmReboot reboots machine id's guest through its VMM's API, as a guest's
// reset does.
func (h *host) vmReboot(t *testing.T, id string) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", filepath.Join(h.cfg.StateDir, "vm", id, apiSocket))
	}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://localhost/api/v1/vm.reboot", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("vm.reboot: %s", resp.Status)
	}
}

// notEligible reports whether err is Migrate's refusal of a guest that has
// not yet run MinUptime: a plain FAILED_PRECONDITION (no ERI reason), which
// the computelet retries as transient, saying the time left.
func notEligible(err error) bool {
	return status.Code(err) == codes.FailedPrecondition && eristatus.Reason(err) == "" &&
		strings.Contains(err.Error(), "not yet eligible for live migration") && strings.Contains(err.Error(), "retry in")
}

// TestMigrateWaitsForTheGuestsMinUptime drives Migrate, against real VMMs,
// the way core's computelet does: a new attempt, repeated while the answer
// is transient. A guest that has run less than MinUptime since its latest
// boot is refused, transiently; then the attempt starts. A reboot restarts
// the window, and so does a restart of the server, which lost its bound of
// the VMM's clock. A repeated Migrate of a started attempt is answered as
// before, whatever the guest's uptime.
func TestMigrateWaitsForTheGuestsMinUptime(t *testing.T) {
	const minUp = 4 * time.Second
	h := newHostWith(t, certtest.NewCA(t), func(c *Config) { c.Migration.MinUptime = minUp })
	r := ref(unique("m"), unique("machine"), 1)
	created := time.Now()
	h.create(t, r, active, spec(""))
	h.wait(t, r.Id, "RUNNING", isState(machinev1alpha1.MachineState_MACHINE_STATE_RUNNING))
	// No target listens behind this token: a started attempt FAILS, and the
	// guest runs on.
	endpoint := "ch-migrate://" + h.cfg.Migration.Advertise + "/unknown"
	migrateUntilStarted := func(what string) (time.Time, string) {
		t.Helper()
		attempt := unique("attempt")
		refused := 0
		for deadline := time.Now().Add(minUp + 30*time.Second); ; {
			_, err := h.client.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: r, TargetEndpoint: endpoint, AttemptId: attempt})
			if err == nil {
				if refused == 0 {
					t.Fatalf("%s: Migrate started at once, want it refused first", what)
				}
				return time.Now(), attempt
			}
			if !notEligible(err) {
				t.Fatalf("%s: Migrate: %v, want a transient refusal or a start", what, err)
			}
			refused++
			if time.Now().After(deadline) {
				t.Fatalf("%s: Migrate still refused: %v", what, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	terminal := func() {
		t.Helper()
		h.wait(t, r.Id, "the attempt FAILED", func(m *machinev1alpha1.Machine) bool {
			return m.GetMigration().GetPhase() == machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED
		})
	}

	started, attempt := migrateUntilStarted("after the boot")
	if d := started.Sub(created); d < minUp {
		t.Fatalf("Migrate started %v after CreateMachine, before the guest ran %v", d, minUp)
	}
	// The started attempt answers as before.
	if resp, err := h.client.Migrate(t.Context(), &machinev1alpha1.MigrateRequest{Ref: r, TargetEndpoint: endpoint, AttemptId: attempt}); err != nil || resp.GetMigration().GetAttemptId() != attempt {
		t.Fatalf("a repeated Migrate of the started attempt: %v, %v", resp, err)
	}
	terminal()

	// A reboot: the window restarts.
	rebooted := time.Now()
	h.vmReboot(t, r.Id)
	if started, _ = migrateUntilStarted("after a reboot"); started.Sub(rebooted) < minUp {
		t.Fatalf("Migrate started %v after the reboot, before the guest ran %v", started.Sub(rebooted), minUp)
	}
	terminal()

	// A reboot, then a restart of the server, which loses its bound of the
	// VMM's clock: the window restarts from the VMM's latest event (the
	// reboot's, or a device's activation after it), never earlier.
	rebooted = time.Now()
	h.vmReboot(t, r.Id)
	h.restart(t)
	if started, _ = migrateUntilStarted("after a reboot and a restart of the server"); started.Sub(rebooted) < minUp {
		t.Fatalf("Migrate started %v after the reboot, before the guest ran %v", started.Sub(rebooted), minUp)
	}
	terminal()
}
