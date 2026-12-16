// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"reflect"
	"testing"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/charttest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
)

// The chart's machineruntime.flags are this binary's flags, at its
// defaults (the required ones aside): passing them changes nothing.
func TestChartFlagsAreTheDefaults(t *testing.T) {
	env := chtest.Require(t)
	required := []string{"--firmware=/fw", "--cloud-hypervisor=" + env.CloudHypervisor, "--disable-live-migration"}
	args := charttest.Args(t, "../../deploy/helm/ectobase-provider-cloud-hypervisor/values.yaml", "machineruntime")
	if len(args) == 0 {
		t.Fatal("the chart has no machineruntime.flags")
	}
	want, err := parseFlags(required)
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseFlags(append(args, required...))
	if err != nil {
		t.Fatalf("the chart's flags %v: %v", args, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the chart's flags %v give\n%+v\nwant the defaults\n%+v", args, got, want)
	}
}

// Every flag of the binary is in the chart's machineruntime.flags, but
// systemd-user (development and tests only) and systemd-private (the
// chart's machineruntime.systemdBus).
func TestChartHasEveryFlag(t *testing.T) {
	values := charttest.Flags(t, "../../deploy/helm/ectobase-provider-cloud-hypervisor/values.yaml", "machineruntime")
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
