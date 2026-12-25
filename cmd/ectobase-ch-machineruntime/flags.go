// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/runtime"
)

// The flags' defaults.
const (
	defaultEndpoint = "unix:///run/ectobase/eri/machine.sock"
	defaultStateDir = "/var/lib/ectobase-ch"
	// relayName is the relay binary, installed next to this one.
	relayName = "ectobase-ch-relay"
)

// executable is this binary's path (a variable for the tests).
var executable = os.Executable

// config is the parsed command line.
type config struct {
	endpoint string
	runtime  runtime.Config
	systemd  launcher.SystemdOptions

	disableLive bool
	listen      string
	advertise   string
	files       migration.Files
	relay       []string
	// relayFlag is --relay as given.
	relayFlag string
	tokenTTL  time.Duration
	minUptime time.Duration

	level slog.Level
}

// defaultRelay is the relay binary next to this one, or "" when this
// binary's path is unknown.
func defaultRelay() string {
	exe, err := executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), relayName)
}

// newFlagSet is the daemon's flags, bound to a new config.
func newFlagSet() (*flag.FlagSet, *config) {
	fs := flag.NewFlagSet("ectobase-ch-machineruntime", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c := &config{}
	fs.StringVar(&c.endpoint, "endpoint", defaultEndpoint, "The ERI socket (MachineRuntime and Identity), unix:///abs/path, mode 0600: the computelet's --machine-runtime-endpoint. A socket another daemon still serves is never replaced.")
	fs.StringVar(&c.runtime.StateDir, "state-dir", defaultStateDir, "node.json, the records and the VM directories (vm/<id>/), locked while the daemon runs. At most 27 bytes: socket paths are limited to 107.")
	fs.StringVar(&c.runtime.ScratchDir, "scratch-dir", "", "The machines' EmptyDisks, allocated in full. Default: <state-dir>/scratch. Best on a filesystem of its own.")
	fs.Int64Var(&c.runtime.ScratchReserve, "scratch-reserve", 0, "Bytes the EmptyDisks leave free when --scratch-dir is on --state-dir's filesystem (the same device id), so the records can still be written. 0: the larger of 64 MiB and 1 % of the filesystem; negative: none. A scratch directory on a filesystem of its own keeps none.")
	fs.StringVar(&c.runtime.Firmware, "firmware", "", "The VMs' firmware: OVMF-cloud-hypervisor's CLOUDHV.fd, resolved through symlinks at startup. Required.")
	fs.StringVar(&c.runtime.CloudHypervisor, "cloud-hypervisor", "cloud-hypervisor", "The cloud-hypervisor binary (v55), looked up on PATH unless absolute, and resolved through symlinks at startup.")
	fs.DurationVar(&c.runtime.GracefulStopTimeout, "graceful-stop-timeout", runtime.DefaultGracefulStopTimeout, "How long POWER_OFF waits for the guest after the ACPI power button before it stops the VM. Keep it below core's offline-migration stop timeout (2m).")
	fs.Int64Var(&c.runtime.MemoryOverhead, "memory-overhead", runtime.DefaultMemoryOverhead, "Bytes added to a machine's memory for its unit's MemoryMax.")
	fs.Func("vm-writable-paths", "Comma-separated absolute paths the VMs may write besides --state-dir and --scratch-dir: where file-backed block_path volumes live. Block devices (krbd) need none.", func(v string) error {
		for _, p := range strings.Split(v, ",") {
			if !filepath.IsAbs(p) {
				return fmt.Errorf("%q is not an absolute path", p)
			}
			c.runtime.WritablePaths = append(c.runtime.WritablePaths, p)
		}
		return nil
	})
	fs.BoolVar(&c.runtime.NoSandbox, "no-sandbox", false, "Run the VM and relay units without systemd's sandboxing (ProtectSystem=strict, NoNewPrivileges, DevicePolicy=closed, ...): for a host where it breaks something.")
	fs.BoolVar(&c.systemd.User, "systemd-user", false, "Run the VMs under the calling user's systemd manager instead of the system's (development and tests only).")
	fs.BoolVar(&c.systemd.Private, "systemd-private", false, "Reach the system manager over systemd's private socket (/run/systemd/private, root only) instead of the D-Bus system bus: for a host without a D-Bus broker, such as a kind node.")
	fs.StringVar(&c.systemd.Prefix, "unit-prefix", launcher.DefaultPrefix, "Prefix of the VM and relay units' names. Two providers on one manager need distinct prefixes and slices.")
	fs.StringVar(&c.systemd.Slice, "slice", launcher.DefaultSlice, "Slice of the VM and relay units. Two providers on one manager need distinct slices.")
	fs.BoolVar(&c.disableLive, "disable-live-migration", true, "Report no live migration, and refuse PrepareMigration and Migrate. The default until live migration on cloud-hypervisor is qualified (docs/operations.md, \"Known issue: the device_tree deadlock\"): qualification and reproduction environments pass --disable-live-migration=false.")
	fs.StringVar(&c.listen, "migration-listen", "", "host:port of the live-migration router: the one port incoming migrations use. Required unless --disable-live-migration.")
	fs.StringVar(&c.advertise, "migration-advertise", "", "host:port other hosts dial for the router: the host of PrepareMigration's endpoints. It must be in this host's certificate; a bare IPv6 host (fd00::1:7461, as $(HOST_IP):<port> renders) is bracketed. Required unless --disable-live-migration.")
	fs.StringVar(&c.files.CA, "migration-ca", "", "PEM CAs of the hosts' migration certificates: those of all cells. This file, --migration-cert and --migration-key are read anew for every migration. Required unless --disable-live-migration.")
	fs.StringVar(&c.files.Number, "migration-ca-number", "", "File with the number of the bundle in --migration-ca, which the daemon reports to the computelet: a host whose number is behind its cell's gets nothing new. Core's ConfigMap ectobase-central-trust has both files. Default: none, reported as 0.")
	fs.StringVar(&c.files.Cert, "migration-cert", "", "PEM certificate of this host, of the organization "+migration.Group+", for TLS server and client use. Required unless --disable-live-migration.")
	fs.StringVar(&c.files.Key, "migration-key", "", "PEM key of --migration-cert. Required unless --disable-live-migration.")
	fs.StringVar(&c.relayFlag, "relay", defaultRelay(), "The ectobase-ch-relay binary, an absolute path, run in a unit of its own per migration. Default: next to this binary.")
	fs.DurationVar(&c.tokenTTL, "migration-token-ttl", runtime.DefaultTokenTTL, "How long a prepared target admits its source.")
	fs.DurationVar(&c.minUptime, "live-migration-min-uptime", runtime.DefaultMinUptime, "Migrate refuses a new attempt (FAILED_PRECONDITION, which the computelet retries) while the guest has run less than this since its latest boot or reboot: a temporary mitigation of a cloud-hypervisor deadlock during the guest's early boot, which it makes rarer and does not remove (docs/operations.md). 0 turns it off.")
	fs.TextVar(&c.level, "log-level", slog.LevelInfo, "Log level: debug, info, warn or error.")
	return fs, c
}

func parseFlags(args []string) (*config, error) {
	fs, c := newFlagSet()
	relay := &c.relayFlag
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(c.endpoint, "unix:///") {
		return nil, fmt.Errorf("--endpoint %q: must be a unix socket, unix:///abs/path", c.endpoint)
	}
	if c.runtime.Firmware == "" {
		return nil, errors.New("--firmware is required")
	}
	if c.systemd.User && c.systemd.Private {
		return nil, errors.New("--systemd-user and --systemd-private are mutually exclusive")
	}
	if !filepath.IsAbs(c.runtime.StateDir) {
		return nil, fmt.Errorf("--state-dir %q must be absolute", c.runtime.StateDir)
	}
	if c.runtime.ScratchDir != "" && !filepath.IsAbs(c.runtime.ScratchDir) {
		return nil, fmt.Errorf("--scratch-dir %q must be absolute", c.runtime.ScratchDir)
	}
	bin, err := exec.LookPath(c.runtime.CloudHypervisor)
	if err != nil {
		return nil, fmt.Errorf("--cloud-hypervisor: %w", err)
	}
	if c.runtime.CloudHypervisor, err = filepath.Abs(bin); err != nil {
		return nil, err
	}
	if c.minUptime < 0 {
		return nil, fmt.Errorf("--live-migration-min-uptime %v is negative", c.minUptime)
	}
	if c.disableLive {
		// A host configured for live migration whose flag was left at its
		// default would silently not migrate.
		for _, f := range []struct{ name, v string }{
			{"--migration-listen", c.listen}, {"--migration-advertise", c.advertise},
			{"--migration-ca", c.files.CA}, {"--migration-ca-number", c.files.Number}, {"--migration-cert", c.files.Cert}, {"--migration-key", c.files.Key},
		} {
			if f.v != "" {
				return nil, fmt.Errorf("%s is set, but live migration is disabled (--disable-live-migration defaults to true until it is qualified): pass --disable-live-migration=false to enable it", f.name)
			}
		}
		return c, nil
	}
	for _, f := range []struct{ name, v string }{
		{"--migration-listen", c.listen}, {"--migration-advertise", c.advertise},
		{"--migration-ca", c.files.CA}, {"--migration-cert", c.files.Cert}, {"--migration-key", c.files.Key},
	} {
		if f.v == "" {
			return nil, fmt.Errorf("%s is required unless --disable-live-migration", f.name)
		}
	}
	if c.advertise, err = advertiseAddr(c.advertise); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(*relay) {
		return nil, fmt.Errorf("--relay %q must be an absolute path", *relay)
	}
	if _, err := exec.LookPath(*relay); err != nil {
		return nil, fmt.Errorf("--relay: %w", err)
	}
	c.relay = []string{*relay}
	return c, nil
}

const helpHeader = `usage: ectobase-ch-machineruntime --firmware=CLOUDHV.fd [flags]
       ectobase-ch-machineruntime roll-forward [--state-dir=DIR] ID
       ectobase-ch-machineruntime probe [--endpoint=unix:///PATH] [--ready]

The cloud-hypervisor MachineRuntime of one host: an ERI server on a unix
socket for core's computelet. Each VM, and each live migration's relay half
(ectobase-ch-relay), runs in a systemd unit of its own and outlives a
restart of this daemon, which re-adopts them. Live migration needs
--migration-listen, --migration-advertise, --migration-ca, --migration-cert
and --migration-key, or is turned off with --disable-live-migration.

roll-forward resolves a live migration stuck after Complete whose target
received the guest; see "roll-forward --help" and docs/operations.md.
probe calls Identity.GetInfo (alive) or, with --ready, Identity.Probe on
the ERI socket, for the chart's exec probes; see "probe --help".

Flags:
`

// helpText is --help: the usage, and every flag with its help and default.
func helpText() string {
	var b strings.Builder
	b.WriteString(helpHeader)
	fs, _ := newFlagSet()
	fs.SetOutput(&b)
	fs.PrintDefaults()
	return b.String()
}

// advertiseAddr checks --migration-advertise, a host:port, and brackets
// an IPv6 host given bare: the chart passes $(HOST_IP):<port>, and the
// node's IP may be IPv6. Its last colon separates the port.
func advertiseAddr(s string) (string, error) {
	if _, _, err := net.SplitHostPort(s); err != nil {
		if i := strings.LastIndex(s, ":"); i > 0 {
			if ip := net.ParseIP(s[:i]); ip != nil && ip.To4() == nil {
				s = net.JoinHostPort(s[:i], s[i+1:])
			}
		}
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", fmt.Errorf("--migration-advertise %q: %w", s, err)
	}
	if host == "" || port == "" {
		return "", fmt.Errorf("--migration-advertise %q: want host:port", s)
	}
	return s, nil
}
