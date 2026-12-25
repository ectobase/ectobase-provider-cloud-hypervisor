// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command ectobase-ch-machineruntime is the cloud-hypervisor MachineRuntime
// of one host: it serves ERI on a unix socket and runs the live-migration
// router, which hands each incoming stream to its migration's relay unit.
// Each VM, and each migration's relay half (ectobase-ch-relay), runs in a
// systemd unit of its own and outlives a restart of this service, which
// re-adopts them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/internal/ctlsock"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/runtime"
)

func main() { os.Exit(runMain(os.Args[1:])) }

func runMain(args []string) int {
	if len(args) > 0 && args[0] == "roll-forward" {
		return rollForward(args[1:])
	}
	if len(args) > 0 && args[0] == "probe" {
		return probe(args[1:])
	}
	c, err := parseFlags(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(os.Stderr, helpText())
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n(see --help)\n", err)
		return 2
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: c.level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c, log); err != nil {
		log.Error("running the MachineRuntime", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends. The VMs and the relay units keep running.
func run(ctx context.Context, c *config, log *slog.Logger) error {
	l, err := launcher.NewSystemd(ctx, c.systemd)
	if err != nil {
		return err
	}
	defer l.Close()
	cfg := c.runtime
	cfg.Launcher, cfg.Log = l, log
	if !c.disableLive {
		// The listener is a router: it does no TLS. The relay units do, with
		// what the TLS files hold when their migration starts.
		ln, err := migration.Listen(c.listen, log)
		if err != nil {
			return fmt.Errorf("migration listener: %w", err)
		}
		defer func() { _ = ln.Close() }()
		cfg.Migration = &runtime.MigrationConfig{
			Listener: ln, Advertise: c.advertise,
			Files: c.files,
			Relay: c.relay, TokenTTL: c.tokenTTL, MinUptime: c.minUptime,
		}
		log.Info("migration router listening", "address", ln.Addr().String(), "advertise", c.advertise, "relay", c.relay[0], "min-uptime", c.minUptime)
	}
	// A second daemon on this endpoint stops here, before it touches a unit.
	// The socket itself comes once the server is up, so it answers at once.
	if err := ctlsock.CheckFree(c.endpoint); err != nil {
		return err
	}
	srv, err := runtime.New(ctx, cfg)
	if err != nil {
		return err
	}
	defer srv.Close()
	if err := os.MkdirAll(filepath.Dir(strings.TrimPrefix(c.endpoint, "unix://")), 0o755); err != nil {
		return err
	}
	lis, err := ctlsock.Listen(c.endpoint)
	if err != nil {
		return err
	}
	g := grpc.NewServer()
	srv.Register(g)
	errc := make(chan error, 1)
	go func() { errc <- g.Serve(lis) }()
	log.Info("serving", "endpoint", c.endpoint, "state-dir", cfg.StateDir)
	select {
	case <-ctx.Done():
		// Stop, not GracefulStop: a console session lasts as long as its client.
		g.Stop()
		return nil
	case err := <-errc:
		return err
	}
}
