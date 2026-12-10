// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package configdisk

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mtools reads a file or the label back from an image.
func mtools(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "MTOOLSRC=/dev/null", "MTOOLS_SKIP_CHECK=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v: %s", args, err, out)
	}
	return string(out)
}

func TestDetect(t *testing.T) {
	for _, tt := range []struct {
		data string
		want Format
	}{
		{`{"ignition":{"version":"3.4.0"}}`, ConfigDrive},
		{`{"ignition":{"version":"3.4.0"},"storage":{}}`, ConfigDrive},
		{`{"ignition":{}}`, NoCloud},
		{`{"ignition":"3"}`, NoCloud},
		{"#cloud-config\nhostname: a\n", NoCloud},
		{"#!/bin/sh\necho hi\n", NoCloud},
		{"", NoCloud},
		{`[1,2]`, NoCloud},
	} {
		if got := Detect([]byte(tt.data)); got != tt.want {
			t.Errorf("Detect(%q) = %v, want %v", tt.data, got, tt.want)
		}
	}
}

func TestNoCloud(t *testing.T) {
	dir := t.TempDir()
	ud := []byte("#cloud-config\nhostname: web\n")
	meta := Meta{InstanceID: "m-1", Hostname: "m-1"}
	a, b := filepath.Join(dir, "a.img"), filepath.Join(dir, "b.img")
	if err := (Builder{}).Build(t.Context(), a, ud, meta); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // a second later: timestamps must not leak in
	if err := (Builder{}).Build(t.Context(), b, ud, meta); err != nil {
		t.Fatal(err)
	}
	ab, _ := os.ReadFile(a)
	bb, _ := os.ReadFile(b)
	if !bytes.Equal(ab, bb) {
		t.Fatal("two builds of the same config disk differ")
	}
	if got := mtools(t, "mtype", "-i", a, "::user-data"); got != string(ud) {
		t.Fatalf("user-data = %q", got)
	}
	if got := mtools(t, "mtype", "-i", a, "::meta-data"); got != "instance-id: \"m-1\"\nlocal-hostname: \"m-1\"\n" {
		t.Fatalf("meta-data = %q", got)
	}
	if got := mtools(t, "mlabel", "-i", a, "-s", "::"); !strings.Contains(got, "Volume label is cidata") {
		t.Fatalf("label: %q", got)
	}
	if fi, _ := os.Stat(a); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode())
	}
}

func TestConfigDrive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.img")
	ud := []byte(`{"ignition":{"version":"3.4.0"}}`)
	if err := (Builder{}).Build(t.Context(), path, ud, Meta{InstanceID: "m-1", Hostname: "web"}); err != nil {
		t.Fatal(err)
	}
	if got := mtools(t, "mtype", "-i", path, "::openstack/latest/user_data"); got != string(ud) {
		t.Fatalf("user_data = %q", got)
	}
	if got := mtools(t, "mtype", "-i", path, "::openstack/latest/meta_data.json"); got != `{"hostname":"web","uuid":"m-1"}` {
		t.Fatalf("meta_data.json = %q", got)
	}
	if got := mtools(t, "mlabel", "-i", path, "-s", "::"); !strings.Contains(got, "Volume label is config-2") {
		t.Fatalf("label: %q", got)
	}
}

func TestLimits(t *testing.T) {
	dir := t.TempDir()
	full := bytes.Repeat([]byte("x"), MaxUserData)
	if err := (Builder{}).Build(t.Context(), filepath.Join(dir, "full.img"), full, Meta{InstanceID: "m", Hostname: "m"}); err != nil {
		t.Fatalf("1 MiB of user data: %v", err)
	}
	if got := mtools(t, "mtype", "-i", filepath.Join(dir, "full.img"), "::user-data"); len(got) != MaxUserData {
		t.Fatalf("read back %d bytes", len(got))
	}
	if err := (Builder{}).Build(t.Context(), filepath.Join(dir, "over.img"), append(full, 'x'), Meta{}); err == nil {
		t.Fatal("user data over the limit was accepted")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestNoCloudMetaDataIsQuoted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.img")
	meta := Meta{InstanceID: "m-1", Hostname: "web: x\n#y \"z\""}
	if err := (Builder{}).Build(t.Context(), path, []byte("#cloud-config\n"), meta); err != nil {
		t.Fatal(err)
	}
	want := "instance-id: \"m-1\"\nlocal-hostname: \"web: x\\n#y \\\"z\\\"\"\n"
	if got := mtools(t, "mtype", "-i", path, "::meta-data"); got != want {
		t.Fatalf("meta-data = %q, want %q", got, want)
	}
}
