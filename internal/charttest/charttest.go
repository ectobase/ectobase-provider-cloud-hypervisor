// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package charttest renders a Helm chart with helm template and reads its
// values, for the tests that hold a chart's flags to its binary's.
package charttest

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

// Release and Namespace are the release name and namespace Render renders
// with.
const (
	Release   = "ectobase"
	Namespace = "ectobase-system"
)

// Flags returns a chart component's flags value (values.yaml's
// <component>.flags), by flag name.
func Flags(t testing.TB, values, component string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(values)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatalf("%s: %v", values, err)
	}
	c, ok := v[component].(map[string]any)
	if !ok {
		t.Fatalf("%s has no %s", values, component)
	}
	flags, ok := c["flags"].(map[string]any)
	if !ok {
		t.Fatalf("%s has no %s.flags", values, component)
	}
	return flags
}

// separator is a YAML document separator line.
var separator = regexp.MustCompile(`(?m)^---\s*$`)

// Render renders chart with helm template and args (values files, --set
// flags) and returns its objects, in order; a failed render fails the
// test.
func Render(t testing.TB, chart string, args ...string) []map[string]any {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatal("helm is not on PATH: run the tests in the dev shell (nix develop)")
	}
	cmd := exec.Command("helm", append([]string{"template", Release, chart, "--namespace", Namespace}, args...)...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm template %s %v: %v\n%s", chart, args, err, errOut.String())
	}
	var objs []map[string]any
	for _, doc := range separator.Split(out.String(), -1) {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("helm template %s %v: %v", chart, args, err)
		}
		if m != nil {
			objs = append(objs, m)
		}
	}
	return objs
}

// Find returns the object of kind and name, failing the test if there is
// none.
func Find(t testing.TB, objs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	for _, o := range objs {
		if md, _ := o["metadata"].(map[string]any); o["kind"] == kind && md["name"] == name {
			return o
		}
	}
	t.Fatalf("the render has no %s %s", kind, name)
	return nil
}

// Container returns a workload's container (or init container) by name.
func Container(t testing.TB, obj map[string]any, name string) map[string]any {
	t.Helper()
	spec := obj
	for _, k := range []string{"spec", "template", "spec"} {
		spec, _ = spec[k].(map[string]any)
	}
	for _, field := range []string{"containers", "initContainers"} {
		cs, _ := spec[field].([]any)
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok && m["name"] == name {
				return m
			}
		}
	}
	t.Fatalf("%v has no container %s", obj["kind"], name)
	return nil
}

// ContainerArgs returns a workload's container's args.
func ContainerArgs(t testing.TB, obj map[string]any, container string) []string {
	t.Helper()
	raw, _ := Container(t, obj, container)["args"].([]any)
	args := make([]string, len(raw))
	for i, a := range raw {
		s, ok := a.(string)
		if !ok {
			t.Fatalf("container %s: arg %d is %T, not a string", container, i, a)
		}
		args[i] = s
	}
	return args
}
