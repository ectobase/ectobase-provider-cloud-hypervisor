// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package version names the provider and its build.
package version

// Provider is the name the provider's ERI endpoint reports through
// Identity.
const Provider = "cloud-hypervisor.ectobase.dev"

// Version is the build's version, set at link time with
// -ldflags "-X github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/version.Version=<v>".
var Version = "dev"
