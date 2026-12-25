// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/certtest"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Hosts of two cells migrate to each other: each has a certificate of its own cell's CA
// and the CAs of both. What a host gets later counts from the next migration on.
func TestHostsOfTwoCells(t *testing.T) {
	a, b := certtest.NewCA(t), certtest.NewCA(t)
	source, target := a.Host(t, "source"), b.Host(t, "target")
	dir := t.TempDir()
	bundle := filepath.Join(dir, "cell-ca.crt")
	number := filepath.Join(dir, "number")
	write(t, bundle, read(t, target.CA))
	write(t, number, "3\n")
	files := Files{CA: bundle, Cert: target.Cert, Key: target.Key, Number: number}
	write(t, filepath.Join(dir, "both"), read(t, source.CA)+read(t, target.CA))
	cconf, _, err := Files{CA: filepath.Join(dir, "both"), Cert: source.Cert, Key: source.Key}.Load()
	if err != nil {
		t.Fatal(err)
	}
	client, err := cconf.Client()
	if err != nil {
		t.Fatal(err)
	}
	h := relay(t)
	try := func(want int64) error {
		t.Helper()
		conf, n, err := files.Load()
		if err != nil || n != want {
			t.Fatalf("Load: number %d, %v; want %d", n, err, want)
		}
		if h.sconf, err = conf.Server(); err != nil {
			t.Fatal(err)
		}
		tg := h.prepare(t, "m", receiver(t), time.Now().Add(time.Minute))
		c, err := Dial(t.Context(), h.endpoint(tg.token), "m", testAttempt, client)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := try(3); err == nil {
		t.Fatal("a target took a host of a cell whose CA it does not have")
	}
	write(t, bundle, read(t, target.CA)+read(t, source.CA))
	write(t, number, "4")
	if err := try(4); err != nil {
		t.Fatalf("with both CAs: %v", err)
	}
}

func TestLoadRefusesWhatNoMigrationCouldUse(t *testing.T) {
	ca := certtest.NewCA(t)
	good, other := ca.Host(t, "good"), ca.Host(t, "other")
	computelet := ca.HostFor(t, "computelet", []string{"ectobase:computelets"}, nil, []net.IP{net.ParseIP("127.0.0.1")})
	dir := t.TempDir()
	empty, letters, negative := filepath.Join(dir, "empty"), filepath.Join(dir, "letters"), filepath.Join(dir, "negative")
	write(t, empty, "")
	write(t, letters, "x")
	write(t, negative, "-1")
	for name, tt := range map[string]struct {
		files Files
		want  string
	}{
		"no CA":                {Files{CA: empty, Cert: good.Cert, Key: good.Key}, "no CA certificate"},
		"no certificate":       {Files{CA: good.CA, Cert: filepath.Join(dir, "none"), Key: good.Key}, "no such file"},
		"another key":          {Files{CA: good.CA, Cert: good.Cert, Key: other.Key}, "private key"},
		"another group":        {Files{CA: good.CA, Cert: computelet.Cert, Key: computelet.Key}, Group},
		"no number yet":        {Files{CA: good.CA, Cert: good.Cert, Key: good.Key, Number: filepath.Join(dir, "none")}, "no such file"},
		"not a number":         {Files{CA: good.CA, Cert: good.Cert, Key: good.Key, Number: letters}, "has no number"},
		"a negative number":    {Files{CA: good.CA, Cert: good.Cert, Key: good.Key, Number: negative}, "has no number"},
		"an empty number file": {Files{CA: good.CA, Cert: good.Cert, Key: good.Key, Number: empty}, "has no number"},
	} {
		if _, n, err := tt.files.Load(); err == nil || n != 0 || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: number %d, %v; want %q", name, n, err, tt.want)
		}
	}
	if _, n, err := (Files{CA: good.CA, Cert: good.Cert, Key: good.Key}).Load(); err != nil || n != 0 {
		t.Errorf("without a number: %d, %v", n, err)
	}
}
