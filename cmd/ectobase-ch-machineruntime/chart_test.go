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
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/charttest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/runtime"
)

const chart = "../../deploy/helm/ectobase-provider-cloud-hypervisor"

// oneHost is the values' smallest list of hosts.
const oneHost = "machineruntime.hosts[0].name=host-1,machineruntime.hosts[0].node=worker-1"

// templateSet are the flags the chart's template sets from other values
// (migrationPort, systemdBus).
var templateSet = []string{
	"migration-listen", "migration-advertise", "migration-ca", "migration-ca-number",
	"migration-cert", "migration-key", "systemd-private",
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
				"--set", oneHost,
				"--set", "machineruntime.systemdBus="+bus)
			args := charttest.ContainerArgs(t, charttest.Find(t, objs, "Deployment", charttest.Release+"-machineruntime-host-1"), "machineruntime")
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
		"--relay=" + fakeExecutable(t, "ectobase-ch-relay"), "--disable-live-migration=false",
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

// podSpec renders the chart with live migration on and returns its
// host's pod spec.
func podSpec(t *testing.T, args ...string) map[string]any {
	t.Helper()
	objs := charttest.Render(t, chart, append([]string{"--set", oneHost,
		"--set", "machineruntime.flags.disable-live-migration=false"}, args...)...)
	ds := charttest.Find(t, objs, "Deployment", charttest.Release+"-machineruntime-host-1")
	spec := ds
	for _, k := range []string{"spec", "template", "spec"} {
		spec, _ = spec[k].(map[string]any)
	}
	return spec
}

func at(m map[string]any, path ...string) any {
	var v any = m
	for _, k := range path {
		mm, _ := v.(map[string]any)
		v = mm[k]
	}
	return v
}

// The pod shares the host's network (the migration port, the taps), not
// its PID namespace: the daemon reaches systemd over a socket and reads
// no host process.
func TestChartPodDoesNotShareTheHostPIDNamespace(t *testing.T) {
	spec := podSpec(t)
	if spec["hostPID"] == true {
		t.Fatal("hostPID: true")
	}
	if spec["hostNetwork"] != true {
		t.Fatal("hostNetwork is not true")
	}
}

// The probes call the daemon's Identity.Probe on its --endpoint:
// liveness and startup that it answers, readiness that it is ready.
func TestChartProbesCallTheEndpoint(t *testing.T) {
	spec := podSpec(t, "--set", "machineruntime.flags.endpoint=unix:///run/ectobase/eri/other.sock")
	c := charttest.Container(t, map[string]any{"spec": map[string]any{"template": map[string]any{"spec": spec}}}, "machineruntime")
	for probe, ready := range map[string]bool{"startupProbe": false, "livenessProbe": false, "readinessProbe": true} {
		raw, _ := at(c, probe, "exec", "command").([]any)
		var cmd []string
		for _, a := range raw {
			cmd = append(cmd, a.(string))
		}
		if len(cmd) < 2 || cmd[0] != "ectobase-ch-machineruntime" || cmd[1] != "probe" {
			t.Errorf("%s: command %v, want ectobase-ch-machineruntime probe", probe, cmd)
			continue
		}
		if !slices.Contains(cmd, "--endpoint=unix:///run/ectobase/eri/other.sock") {
			t.Errorf("%s: command %v lacks the endpoint", probe, cmd)
		}
		if slices.Contains(cmd, "--ready") != ready {
			t.Errorf("%s: command %v: --ready %v, want %v", probe, cmd, !ready, ready)
		}
		// The client waits longer than the daemon's readiness deadline, so a
		// silent systemd manager reads "not ready", and kubelet longer still.
		timeout := time.Duration(0)
		for _, a := range cmd {
			if v, ok := strings.CutPrefix(a, "--timeout="); ok {
				timeout, _ = time.ParseDuration(v)
			}
		}
		if timeout <= runtime.ProbeReadyDeadline {
			t.Errorf("%s: --timeout %v, want more than the daemon's %v", probe, timeout, runtime.ProbeReadyDeadline)
		}
		if s, _ := at(c, probe, "timeoutSeconds").(float64); time.Duration(s)*time.Second <= timeout {
			t.Errorf("%s: timeoutSeconds %v, want more than --timeout %v", probe, s, timeout)
		}
	}
}

// Both containers have resources; the unprivileged init container runs
// under the pod's RuntimeDefault seccomp profile, without capabilities.
func TestChartResourcesAndSeccomp(t *testing.T) {
	spec := podSpec(t)
	if got := at(spec, "securityContext", "seccompProfile", "type"); got != "RuntimeDefault" {
		t.Errorf("the pod's seccompProfile: %v, want RuntimeDefault", got)
	}
	wrap := map[string]any{"spec": map[string]any{"template": map[string]any{"spec": spec}}}
	for _, name := range []string{"install-host", "machineruntime"} {
		c := charttest.Container(t, wrap, name)
		if at(c, "resources", "requests", "memory") == nil || at(c, "resources", "limits", "memory") == nil {
			t.Errorf("%s: resources %v, want memory requests and limits", name, c["resources"])
		}
	}
	init := charttest.Container(t, wrap, "install-host")
	if at(init, "securityContext", "privileged") == true {
		t.Error("install-host is privileged")
	}
	if at(init, "securityContext", "allowPrivilegeEscalation") != false {
		t.Error("install-host: allowPrivilegeEscalation is not false")
	}
	if drop, _ := at(init, "securityContext", "capabilities", "drop").([]any); !slices.Contains(drop, any("ALL")) {
		t.Errorf("install-host drops capabilities %v, want ALL", drop)
	}
}

// The router listens on every address of either family.
func TestChartMigrationListenIsDualStack(t *testing.T) {
	objs := charttest.Render(t, chart, "--set", oneHost, "--set", "machineruntime.flags.disable-live-migration=false")
	args := charttest.ContainerArgs(t, charttest.Find(t, objs, "Deployment", charttest.Release+"-machineruntime-host-1"), "machineruntime")
	if !slices.Contains(args, "--migration-listen=:7461") {
		t.Fatalf("args %v, want --migration-listen=:7461", args)
	}
}

// install-host sees the host's transient unit files, read-only, to keep
// the bundle directories a unit runs.
func TestChartInstallHostSeesTheTransientUnits(t *testing.T) {
	spec := podSpec(t)
	init := charttest.Container(t, map[string]any{"spec": map[string]any{"template": map[string]any{"spec": spec}}}, "install-host")
	cmd, _ := init["command"].([]any)
	if !slices.Contains(cmd, any("--units-dir=/run/systemd/transient")) {
		t.Errorf("install-host: command %v lacks --units-dir=/run/systemd/transient", cmd)
	}
	mounts, _ := init["volumeMounts"].([]any)
	var mount map[string]any
	for _, m := range mounts {
		if mm := m.(map[string]any); mm["mountPath"] == "/run/systemd/transient" {
			mount = mm
		}
	}
	if mount == nil || mount["readOnly"] != true {
		t.Fatalf("install-host: the mount of /run/systemd/transient %v, want it read-only", mount)
	}
	vols, _ := spec["volumes"].([]any)
	for _, v := range vols {
		if vm := v.(map[string]any); vm["name"] == mount["name"] {
			if at(vm, "hostPath", "path") != "/run/systemd/transient" {
				t.Errorf("volume %v, want the host's /run/systemd/transient", vm)
			}
			return
		}
	}
	t.Errorf("no volume %v", mount["name"])
}

// The pod sees the files that the VMs write, and nothing around them, so that the
// daemon does not take one for a block device. A path that the host lacks is not made.
func TestChartMountsTheWritablePaths(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  []string
	}{
		{"", nil},
		{`/srv/disks\,/data\,/data`, []string{"/srv/disks", "/data"}},
		{"{/srv/disks,/data}", []string{"/srv/disks", "/data"}},
	} {
		spec := podSpec(t, "--set", "machineruntime.flags.vm-writable-paths="+tt.value)
		paths := map[any]any{}
		vols, _ := spec["volumes"].([]any)
		for _, v := range vols {
			vm := v.(map[string]any)
			if at(vm, "hostPath", "type") == "Directory" {
				paths[vm["name"]] = at(vm, "hostPath", "path")
			}
		}
		c := charttest.Container(t, map[string]any{"spec": map[string]any{"template": map[string]any{"spec": spec}}}, "machineruntime")
		var got []string
		mounts, _ := c["volumeMounts"].([]any)
		for _, m := range mounts {
			mm := m.(map[string]any)
			path, ok := paths[mm["name"]]
			if !ok {
				continue
			}
			if mm["mountPath"] != path || mm["readOnly"] != true || mm["mountPropagation"] != "HostToContainer" {
				t.Errorf("%q: the mount %v of the host's %v", tt.value, mm, path)
			}
			got = append(got, path.(string))
		}
		if !slices.Equal(got, tt.want) || len(paths) != len(tt.want) {
			t.Errorf("%q: mounts %v of the volumes %v, want %v", tt.value, got, paths, tt.want)
		}
	}
}

// Each host has a Deployment of its own, on its node, and mounts only its own key. What
// the daemon reads for migrations is mounted as directories, so that it changes in the
// running pod.
func TestChartHasOneDeploymentPerHost(t *testing.T) {
	const second = "machineruntime.hosts[1].name=host-2,machineruntime.hosts[1].node=worker-2"
	args := []string{"--set", oneHost, "--set", second, "--set", "machineruntime.flags.disable-live-migration=false"}
	objs := charttest.Render(t, chart, args...)
	for host, node := range map[string]string{"host-1": "worker-1", "host-2": "worker-2"} {
		d := charttest.Find(t, objs, "Deployment", charttest.Release+"-machineruntime-"+host)
		if at(d, "spec", "strategy", "type") != "Recreate" || at(d, "spec", "selector", "matchLabels", "ectobase.dev/machineruntime-host") != host {
			t.Errorf("%s: spec %v", host, d["spec"])
		}
		if got := at(d, "spec", "template", "spec", "nodeSelector", "kubernetes.io/hostname"); got != node {
			t.Errorf("%s runs on node %v, want %s", host, got, node)
		}
		vols, _ := at(d, "spec", "template", "spec", "volumes").([]any)
		var secrets []any
		for _, v := range vols {
			if s := at(v.(map[string]any), "secret", "secretName"); s != nil {
				secrets = append(secrets, s)
			}
		}
		if !slices.Equal(secrets, []any{"ectobase-migration-" + host}) {
			t.Errorf("%s mounts the Secrets %v, want its own only", host, secrets)
		}
		mounts, _ := charttest.Container(t, d, "machineruntime")["volumeMounts"].([]any)
		dirs := map[string]bool{}
		for _, m := range mounts {
			if m := m.(map[string]any); m["subPath"] == nil {
				dirs[m["mountPath"].(string)] = true
			}
		}
		for _, a := range charttest.ContainerArgs(t, d, "machineruntime") {
			name, path, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			switch name {
			case "migration-ca", "migration-ca-number", "migration-cert", "migration-key":
				if !dirs[filepath.Dir(path)] {
					t.Errorf("%s: %s is in no mounted directory", host, a)
				}
			}
		}
	}
}
