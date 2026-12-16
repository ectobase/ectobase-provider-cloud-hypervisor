// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/charttest"
)

const chart = "../../deploy/helm/ectobase-provider-cloud-hypervisor"

// templateSet are the flags the chart's template sets from other values
// (migrationPort, migrationTLSSecret, systemdBus).
var templateSet = []string{
	"migration-listen", "migration-advertise", "migration-ca", "migration-cert",
	"migration-key", "systemd-private",
}

// fakeExecutable is an executable file in a directory of the test's own.
func fakeExecutable(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// The chart's rendered args of the machineruntime container are this
// binary's flags, at its defaults, but those the template sets from
// other values: passing them changes nothing. The image's entrypoint
// adds --cloud-hypervisor, --firmware and --relay.
func TestChartFlagsAreTheDefaults(t *testing.T) {
	for _, bus := range []string{"system", "private"} {
		t.Run(bus, func(t *testing.T) {
			objs := charttest.Render(t, chart,
				"--set", "machineruntime.migrationTLSSecret=migration-tls",
				"--set", "machineruntime.systemdBus="+bus)
			args := charttest.ContainerArgs(t, charttest.Find(t, objs, "DaemonSet", charttest.Release+"-machineruntime"), "machineruntime")
			if len(args) == 0 {
				t.Fatal("the chart renders no args")
			}
			entrypoint := []string{
				"--cloud-hypervisor=" + fakeExecutable(t, "cloud-hypervisor"),
				"--firmware=/fw",
				"--relay=" + fakeExecutable(t, "ectobase-ch-relay"),
			}
			set := slices.Clone(entrypoint)
			for _, a := range args {
				name, _, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
				if slices.Contains(templateSet, name) {
					set = append(set, a)
				}
			}
			want, err := parseFlags(set)
			if err != nil {
				t.Fatalf("the template's own flags %v: %v", set, err)
			}
			got, err := parseFlags(append(slices.Clone(entrypoint), args...))
			if err != nil {
				t.Fatalf("the chart's flags %v: %v", args, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("the chart's flags %v give\n%+v\nwant the defaults\n%+v", args, got, want)
			}
		})
	}
}

// Every flag of the binary is in the chart's machineruntime.flags, but
// systemd-user (development and tests only) and systemd-private (the
// chart's machineruntime.systemdBus).
func TestChartHasEveryFlag(t *testing.T) {
	values := charttest.Flags(t, chart+"/values.yaml", "machineruntime")
	fs, _ := newFlagSet()
	fs.VisitAll(func(f *flag.Flag) {
		switch f.Name {
		case "systemd-user", "systemd-private":
			return
		}
		if _, ok := values[f.Name]; !ok {
			t.Errorf("the chart has no machineruntime.flags.%s", f.Name)
		}
	})
}

// The chart advertises $(HOST_IP):<port>, which is not a host:port when
// the node's IP is IPv6: the binary brackets it.
func TestParseFlagsBracketsAnIPv6Advertise(t *testing.T) {
	live := []string{
		"--cloud-hypervisor=" + fakeExecutable(t, "cloud-hypervisor"),
		"--firmware=/fw",
		"--relay=" + fakeExecutable(t, "ectobase-ch-relay"),
		"--migration-listen=:7461", "--migration-ca=ca", "--migration-cert=c", "--migration-key=k",
	}
	for in, want := range map[string]string{
		"fd00::1:7461":      "[fd00::1]:7461",
		"[fd00::1]:7461":    "[fd00::1]:7461",
		"10.0.0.1:7461":     "10.0.0.1:7461",
		"host.example:7461": "host.example:7461",
	} {
		c, err := parseFlags(append(slices.Clone(live), "--migration-advertise="+in))
		if err != nil || c.advertise != want {
			t.Errorf("--migration-advertise=%s: %q, %v; want %q", in, c.advertise, err, want)
		}
	}
	for _, bad := range []string{"fd00::1", "10.0.0.1", "host:"} {
		if _, err := parseFlags(append(slices.Clone(live), "--migration-advertise="+bad)); err == nil {
			t.Errorf("--migration-advertise=%s: no error", bad)
		}
	}
}
