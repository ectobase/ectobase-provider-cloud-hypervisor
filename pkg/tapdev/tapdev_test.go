// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package tapdev_test

import (
	"net"
	"os"
	"testing"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/chtest"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/tapdev"
)

// TestMain creates taps in a user and network namespace of the test's own.
func TestMain(m *testing.M) { os.Exit(chtest.InUserNS(m)) }

func TestOpen(t *testing.T) {
	if os.Geteuid() != 0 {
		if os.Getenv(chtest.EnvRequire) == "1" {
			t.Fatal("integration environment missing: needs root in a user namespace (chtest.InUserNS)")
		}
		t.Skip("needs root in a user namespace (chtest.InUserNS)")
	}
	for _, tt := range []struct {
		name   string
		queues int
	}{{"ectotest1q", 1}, {"ectotest4q", 4}} {
		files, err := tapdev.Open(tt.name, tt.queues)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != tt.queues || len(tapdev.Fds(files)) != tt.queues {
			t.Fatalf("%s: %d files", tt.name, len(files))
		}
		if _, err := net.InterfaceByName(tt.name); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		tapdev.Close(files)
		// Not persistent: the tap goes with its last descriptor.
		if _, err := net.InterfaceByName(tt.name); err == nil {
			t.Fatalf("%s outlived its descriptors", tt.name)
		}
	}
	if _, err := tapdev.Open("ectotest0", 0); err == nil {
		t.Fatal("zero queues were accepted")
	}
}
