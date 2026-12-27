// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/runtime"
)

const rollForwardUsage = `usage: ectobase-ch-machineruntime roll-forward [--state-dir=DIR] ID

Resolves, on the source host, a live migration stuck after Complete whose
target received the guest: the target machine's events.json has
migration-receive-finished. It records complete-acked in <state-dir>/vm/ID/,
and the daemon then reports the migration SUCCEEDED; core promotes the
target. Run it only after checking the target, as
https://cloud-hypervisor.ectobase.dev/operate/stuck-migration/ says. ID is the source
machine's id.

Flags:
`

// rollForward is the roll-forward subcommand; it returns the exit status.
func rollForward(args []string) int {
	fs := flag.NewFlagSet("roll-forward", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stateDir := fs.String("state-dir", defaultStateDir, "The daemon's --state-dir.")
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(os.Stderr, rollForwardUsage)
		fs.SetOutput(os.Stderr)
		fs.PrintDefaults()
		return 0
	}
	if err == nil && fs.NArg() != 1 {
		err = errors.New("roll-forward needs the source machine's id")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n%s", err, rollForwardUsage)
		return 2
	}
	id := fs.Arg(0)
	if err := runtime.RollForward(*stateDir, id); err != nil {
		fmt.Fprintf(os.Stderr, "roll-forward: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "machine %s: complete-acked recorded; the daemon reports the migration SUCCEEDED\n", id)
	return 0
}
