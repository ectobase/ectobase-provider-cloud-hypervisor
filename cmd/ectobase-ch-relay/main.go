// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command ectobase-ch-relay is one live migration's relay half. The
// provider runs it in a unit of its own (<prefix><id>:relay.service), in
// the VM's directory, with the path of its relay.json: the source half
// carries the source VMM's stream to the target and records the
// switchover; the target half takes the router's connection, checks the
// token and carries the stream to the target VMM. It outlives the
// provider, so a provider's restart never cuts a migration.
package main

import (
	"os"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
)

func main() { os.Exit(migration.Main(os.Args[1:])) }
