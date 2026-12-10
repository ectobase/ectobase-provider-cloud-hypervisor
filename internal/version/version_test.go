// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package version

import "testing"

func TestProvider(t *testing.T) {
	if Provider != "cloud-hypervisor.ectobase.dev" {
		t.Fatalf("Provider = %q, want cloud-hypervisor.ectobase.dev", Provider)
	}
	if Version == "" {
		t.Fatal("Version must not be empty")
	}
}
