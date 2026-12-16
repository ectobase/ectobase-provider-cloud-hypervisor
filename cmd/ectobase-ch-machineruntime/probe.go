// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
)

const probeUsage = `usage: ectobase-ch-machineruntime probe [--endpoint=unix:///PATH] [--ready]

Calls Identity.Probe on the daemon's ERI socket: the chart's exec probes.
It exits 0 when the daemon answers (liveness), with --ready only when it
also reports ready, that is, its systemd manager answers (readiness);
1 otherwise.

Flags:
`

// probe is the probe subcommand; it returns the exit status.
func probe(args []string) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	endpoint := fs.String("endpoint", defaultEndpoint, "The daemon's --endpoint.")
	ready := fs.Bool("ready", false, "Require the daemon to report ready, not only to answer.")
	timeout := fs.Duration("timeout", 5*time.Second, "How long to wait for the answer.")
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(os.Stderr, probeUsage)
		fs.SetOutput(os.Stderr)
		fs.PrintDefaults()
		return 0
	}
	if err == nil && !strings.HasPrefix(*endpoint, "unix:///") {
		err = fmt.Errorf("--endpoint %q: must be a unix socket, unix:///abs/path", *endpoint)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n%s", err, probeUsage)
		return 2
	}
	conn, err := socket.Dial(*endpoint)
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe: %v\n", err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	resp, err := identityv1alpha1.NewIdentityClient(conn).Probe(ctx, &identityv1alpha1.ProbeRequest{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe: %v\n", err)
		return 1
	}
	if *ready && !resp.GetReady() {
		fmt.Fprintln(os.Stderr, "probe: the daemon is not ready (its systemd manager does not answer)")
		return 1
	}
	return 0
}
