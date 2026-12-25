// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package runtime is the cloud-hypervisor MachineRuntime: an ERI server
// that runs each machine as a cloud-hypervisor VM in its own launcher unit.
// Every answer derives from the durable record (pkg/vmstate) and the live
// state of the unit and the VMM; nothing is held only in memory, so a
// restarted server re-adopts its running VMs.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/configdisk"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/console"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// The defaults of Config.
const (
	DefaultGracefulStopTimeout = 60 * time.Second
	DefaultMemoryOverhead      = 64 << 20
	DefaultCallTimeout         = 10 * time.Second
	DefaultTokenTTL            = 10 * time.Minute
	// DefaultMinUptime is MigrationConfig.MinUptime's default for the
	// daemon (--live-migration-min-uptime), from the measurements in
	// docs/operations.md.
	DefaultMinUptime = 10 * time.Second
	// DefaultScratchReserve is the least ScratchReserve keeps by default.
	DefaultScratchReserve = 64 << 20
)

// Config configures a Server.
type Config struct {
	// StateDir holds the records and the VMs' directories. Required,
	// absolute, and short enough for the sockets in a machine's directory
	// (at most 107 bytes for StateDir/vm/<63-byte id>/migrate.sock).
	StateDir string
	// WritablePaths are paths the VMMs may write besides StateDir and
	// ScratchDir: where file-backed block_paths live. Block devices need
	// none.
	WritablePaths []string
	// NoSandbox runs the VMM and relay units without systemd's sandboxing
	// (vmmSandbox, relaySandbox).
	NoSandbox bool
	// ScratchDir holds the machines' EmptyDisks, allocated in full, in
	// <ScratchDir>/<id>/. Absolute; default <StateDir>/scratch. Best on a
	// filesystem of its own, so scratch disks cannot fill the records'
	// filesystem.
	ScratchDir string
	// ScratchReserve is how many bytes EmptyDisks leave free on the
	// scratch filesystem when it is also StateDir's, so that the records
	// can still be written: 0 is the larger of DefaultScratchReserve and
	// 1 % of the filesystem, a negative value none. A ScratchDir on a
	// filesystem of its own keeps none.
	ScratchReserve int64
	// CloudHypervisor is the VMM binary, an absolute path. Required.
	CloudHypervisor string
	// Firmware is the VMs' firmware (OVMF-cloud-hypervisor's CLOUDHV.fd).
	// Required.
	Firmware string
	// Launcher runs the VMMs. Required.
	Launcher launcher.Launcher
	// ConfigDisk builds the config disks.
	ConfigDisk configdisk.Builder
	// GracefulStopTimeout is how long POWER_OFF waits for the guest to
	// power off after the ACPI power button before it stops the VM.
	GracefulStopTimeout time.Duration
	// MemoryOverhead is added to a machine's memory for its unit's
	// MemoryMax.
	MemoryOverhead int64
	// CallTimeout bounds each VMM API call.
	CallTimeout time.Duration
	// Migration enables live migration; nil disables it.
	Migration *MigrationConfig
	// Log is the server's logger; nil discards.
	Log *slog.Logger
}

// MigrationConfig is the live-migration relay of this host.
type MigrationConfig struct {
	// Listener is this host's relay listener (migration.Listen).
	Listener *migration.Listener
	// Advertise is the host:port of Listener that other hosts dial: the
	// host of PrepareMigration's endpoints.
	Advertise string
	// Files are this host's TLS files. The daemon reads them for each migration and
	// hands their content to its relay.
	Files migration.Files
	// Relay is the relay command: the ectobase-ch-relay binary (an
	// absolute path) and any arguments before its relay.json, which it
	// runs in a unit of its own per migration (<prefix><id>:relay).
	Relay []string
	// TokenTTL is how long a prepared target admits its source.
	TokenTTL time.Duration
	// MinUptime: Migrate refuses a new attempt, transiently, while the
	// guest has run less than this since its latest start (uptime.go): a
	// temporary mitigation of a cloud-hypervisor deadlock during the
	// guest's early boot. 0 turns it off.
	MinUptime time.Duration
}

func (c Config) withDefaults() Config {
	if c.ScratchDir == "" && c.StateDir != "" {
		c.ScratchDir = filepath.Join(c.StateDir, "scratch")
	}
	if c.GracefulStopTimeout == 0 {
		c.GracefulStopTimeout = DefaultGracefulStopTimeout
	}
	if c.MemoryOverhead == 0 {
		c.MemoryOverhead = DefaultMemoryOverhead
	}
	if c.CallTimeout == 0 {
		c.CallTimeout = DefaultCallTimeout
	}
	if c.Migration != nil && c.Migration.TokenTTL == 0 {
		m := *c.Migration
		m.TokenTTL = DefaultTokenTTL
		c.Migration = &m
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	return c
}

// Server is the MachineRuntime server.
type Server struct {
	machinev1alpha1.UnimplementedMachineRuntimeServer
	cfg   Config
	store *vmstate.Store
	log   *slog.Logger

	// ctx ends with Close; background work runs under it.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// mu guards the tracker and node.json.
	mu      sync.Mutex
	tracker *subject.Tracker

	// locks serialize the calls on one machine, by valid id only. Lock
	// order: a machine's lock, then mu.
	locksMu sync.Mutex
	locks   map[string]*machineLock

	bgMu sync.Mutex
	bg   map[string]*task

	sessions console.Sessions
	// execs end the machines' console sessions.
	execMu sync.Mutex
	execs  map[string]context.CancelCauseFunc

	// exited are the machines whose VMM's end was logged.
	exitedMu sync.Mutex
	exited   map[string]bool
	// attempts binds every migration attempt the records hold, tombstones
	// included, to its source machine's id (see claimAttempt). Lock order:
	// a machine's lock, then attemptsMu.
	attemptsMu sync.Mutex
	attempts   map[string]string
	// clocks are, by machine, an upper bound of the origin of its VMM's
	// event-monitor clock (uptime.go). Lock order: a machine's lock, then
	// clockMu.
	clockMu sync.Mutex
	clocks  map[string]time.Time
	// noFreezer, when set, is why the cgroup freezer does not work for
	// this host's units: live migration, enabled, is unavailable then,
	// until a retried check succeeds (retryFreezer). Guarded by freezerMu.
	freezerMu sync.Mutex
	noFreezer string
	// group is the migration group, with live migration enabled.
	group string
	// vmmVersion is the VMM's --version line: live migration needs
	// PinnedVMM.
	vmmVersion string
	// promoteHook, when set, runs in Promote of a received target once it
	// persisted Promoting, before (resumed false) and after (true) the
	// resume: an error ends the Promote there, as the provider's crash
	// would (tests).
	promoteHook func(id string, resumed bool) error
	// relayTest are the source relays' test hooks (tests).
	relayTest migration.RelayTest
	// migrateHook, when set, runs in Migrate of a new attempt under the
	// machine's lock, between its tombstone check and the relay's start
	// (tests).
	migrateHook func()
	// relayUnsandboxed runs the relays without a sandbox (tests: a
	// sandboxed unit of a user manager gets a user namespace of its own,
	// from which the relay cannot enter the tests' network namespace).
	relayUnsandboxed bool
	// lock holds the state directory (lockStateDir) until Close.
	stateLock *os.File
	// scratchShared: the scratch directory is on the state directory's
	// filesystem, and EmptyDisks keep the reserve free (scratchRoom).
	scratchShared bool
}

// New opens the state directory, restores the epoch tracker, and
// re-adopts the machines: their VMMs kept running in their units.
func New(ctx context.Context, cfg Config) (*Server, error) {
	cfg = cfg.withDefaults()
	switch {
	case cfg.Launcher == nil:
		return nil, errors.New("runtime: Config.Launcher is required")
	case !filepath.IsAbs(cfg.CloudHypervisor):
		return nil, fmt.Errorf("runtime: Config.CloudHypervisor %q must be an absolute path", cfg.CloudHypervisor)
	case cfg.Firmware == "":
		return nil, errors.New("runtime: Config.Firmware is required")
	case cfg.Migration != nil && (len(cfg.Migration.Relay) == 0 || !filepath.IsAbs(cfg.Migration.Relay[0])):
		return nil, errors.New("runtime: Config.Migration.Relay needs the relay binary's absolute path")
	case cfg.Migration != nil && (cfg.Migration.Files.CA == "" || cfg.Migration.Files.Cert == "" || cfg.Migration.Files.Key == ""):
		return nil, errors.New("runtime: Config.Migration.Files needs CA, Cert and Key")
	}
	if err := checkStateDir(cfg.StateDir); err != nil {
		return nil, fmt.Errorf("runtime: Config.StateDir: %w", err)
	}
	if !filepath.IsAbs(cfg.ScratchDir) {
		return nil, fmt.Errorf("runtime: Config.ScratchDir %q must be an absolute path", cfg.ScratchDir)
	}
	// 0700 also when it exists: the chart's hostPath creates it 0755.
	if err := os.MkdirAll(cfg.ScratchDir, 0o700); err != nil {
		return nil, fmt.Errorf("runtime: Config.ScratchDir: %w", err)
	}
	if err := os.Chmod(cfg.ScratchDir, 0o700); err != nil {
		return nil, fmt.Errorf("runtime: Config.ScratchDir: %w", err)
	}
	// What the VMs run, resolved now: the migration group describes it, and
	// a link that moves on later (a profile, a current-system path) changes
	// neither the units' binary nor the machines' firmware link.
	var err error
	if cfg.Firmware, err = filepath.EvalSymlinks(cfg.Firmware); err != nil {
		return nil, fmt.Errorf("runtime: firmware: %w", err)
	}
	if cfg.Firmware, err = filepath.Abs(cfg.Firmware); err != nil {
		return nil, fmt.Errorf("runtime: firmware: %w", err)
	}
	if cfg.CloudHypervisor, err = filepath.EvalSymlinks(cfg.CloudHypervisor); err != nil {
		return nil, fmt.Errorf("runtime: cloud-hypervisor: %w", err)
	}
	out, err := exec.CommandContext(ctx, cfg.CloudHypervisor, "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("runtime: %s --version: %w", cfg.CloudHypervisor, err)
	}
	var group string
	if cfg.Migration != nil {
		if group, err = migrationGroup(strings.TrimSpace(string(out)), cfg.Firmware); err != nil {
			return nil, fmt.Errorf("runtime: the migration group: %w", err)
		}
	}
	lock, err := lockStateDir(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = lock.Close()
		}
	}()
	store, err := vmstate.Open(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if err := checkStateOwned(ctx, store, cfg.Launcher); err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	shared, err := sameFilesystem(cfg.StateDir, cfg.ScratchDir)
	if err != nil {
		return nil, fmt.Errorf("runtime: Config.ScratchDir: %w", err)
	}
	subjects, err := store.LoadSubjects()
	if err != nil {
		return nil, err
	}
	tracker := subject.NewTracker(subject.NodeTier)
	for id, st := range subjects {
		if err := tracker.Restore(id, st); err != nil {
			return nil, fmt.Errorf("runtime: restoring the epochs: %w", err)
		}
	}
	sctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg: cfg, store: store, log: cfg.Log, ctx: sctx, cancel: cancel,
		tracker: tracker, locks: map[string]*machineLock{}, bg: map[string]*task{}, exited: map[string]bool{}, attempts: map[string]string{}, clocks: map[string]time.Time{},
		execs:         map[string]context.CancelCauseFunc{},
		stateLock:     lock,
		group:         group,
		vmmVersion:    strings.TrimSpace(string(out)),
		scratchShared: shared,
	}
	ok = true // s.Close lets go of the lock from here on
	if cfg.Migration != nil && s.vmmVersion != PinnedVMM {
		s.log.Warn("live migration is unavailable: the paused receive is implemented for the pinned VMM only (live-migration is advertised \"false\"; PrepareMigration and Migrate are UNSUPPORTED)", "vmm", s.vmmVersion, "pinned", PinnedVMM)
	}
	if shared {
		_, reserve, err := s.scratchRoom()
		if err != nil {
			s.Close()
			return nil, err
		}
		s.log.Warn("the scratch directory shares a filesystem with the state directory: scratch disks could fill the filesystem the records are written to, and keep a reserve free; give the scratch directory a filesystem of its own", "scratch-dir", cfg.ScratchDir, "state-dir", cfg.StateDir, "reserve-bytes", reserve)
	}
	warnUnloadedRbd(s.log, cfg, rbdModule)
	if err := s.adopt(ctx); err != nil {
		s.Close()
		return nil, err
	}
	if cfg.Migration != nil {
		// After adopt, which kills a check unit a crash left.
		if err := checkFreezer(ctx, cfg.Launcher, cfg.CloudHypervisor, cfg.StateDir, s.vmmSandbox()); err != nil {
			s.setNoFreezer(err.Error())
			s.log.Warn("live migration is unavailable: the cgroup freezer does not work for this host's units (live-migration is advertised \"false\"; PrepareMigration and Migrate are UNSUPPORTED); the check is retried", "error", err, "every", freezerRetry)
			s.startBackground("freezer-check", s.retryFreezer)
		}
	}
	return s, nil
}

// Register installs the MachineRuntime and Identity services.
func (s *Server) Register(g *grpc.Server) {
	machinev1alpha1.RegisterMachineRuntimeServer(g, s)
	s.registerIdentity(g)
}

// Close stops the server's background work. The VMs and the migrations'
// relay units keep running.
func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
	_ = s.stateLock.Close()
}

// machineLock is a machine's lock; refs counts its holders and waiters.
type machineLock struct {
	sync.Mutex
	refs int
}

// lock takes machine id's lock. The entry lives while someone holds or
// waits for it, so the map holds only the machines in use.
func (s *Server) lock(id string) func() {
	s.locksMu.Lock()
	l, ok := s.locks[id]
	if !ok {
		l = &machineLock{}
		s.locks[id] = l
	}
	l.refs++
	s.locksMu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		s.locksMu.Lock()
		defer s.locksMu.Unlock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, id)
		}
	}
}

// task is background work under a key.
type task struct{ cancel context.CancelFunc }

// goBackground runs fn under key, replacing what ran under key.
func (s *Server) goBackground(key string, fn func(ctx context.Context)) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if old, ok := s.bg[key]; ok {
		old.cancel()
	}
	s.spawn(key, fn)
}

// startBackground runs fn under key unless work runs under key already.
func (s *Server) startBackground(key string, fn func(ctx context.Context)) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if _, ok := s.bg[key]; ok {
		return
	}
	s.spawn(key, fn)
}

// spawn runs fn under key; bgMu is held. The key is free again once fn
// returned.
func (s *Server) spawn(key string, fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(s.ctx)
	t := &task{cancel: cancel}
	s.bg[key] = t
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		fn(ctx)
		s.bgMu.Lock()
		if s.bg[key] == t {
			delete(s.bg, key)
		}
		s.bgMu.Unlock()
	}()
}

// stopBackground ends the work under key.
func (s *Server) stopBackground(key string) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if t, ok := s.bg[key]; ok {
		t.cancel()
		delete(s.bg, key)
	}
}

// stopAllBackground ends machine id's work.
func (s *Server) stopAllBackground(id string) {
	for _, kind := range []string{"stop", "send", "unstick", "recv", "watch-recv"} {
		s.stopBackground(kind + "/" + id)
	}
}

// client is machine id's VMM API client.
func (s *Server) client(id string) *chapi.Client {
	c := chapi.New(filepath.Join(s.store.Dir(id), apiSocket))
	c.Timeout = s.cfg.CallTimeout
	return c
}

// saveSubjects writes the tracker to node.json; mu is held.
func (s *Server) saveSubjects() error {
	all := map[string]subject.SubjectState{}
	for _, id := range s.tracker.SubjectIDs() {
		if st, ok := s.tracker.Snapshot(id); ok {
			all[id] = st
		}
	}
	return s.store.SaveSubjects(all)
}

// withSubject runs fn on the tracker and persists subj's new state, when
// it changed; if that fails, subj's state is rolled back and the call is
// Unavailable. A call that changed nothing (a repeated Create, which the
// computelet sends every resync) writes nothing.
func (s *Server) withSubject(subj string, fn func(*subject.Tracker) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, had := s.tracker.Snapshot(subj)
	if err := fn(s.tracker); err != nil {
		return err
	}
	if after, has := s.tracker.Snapshot(subj); has == had && reflect.DeepEqual(after, before) {
		return nil
	}
	if err := s.saveSubjects(); err != nil {
		if had {
			_ = s.tracker.Restore(subj, before)
		} else {
			s.tracker.Forget(subj)
		}
		return status.Errorf(codes.Unavailable, "persisting the epochs: %v", err)
	}
	return nil
}

// checkRef validates a MachineRef.
func checkRef(ref *machinev1alpha1.MachineRef) error {
	if !vmstate.ValidID(ref.GetId()) || !vmstate.ValidID(ref.GetMachineId()) {
		return status.Errorf(codes.InvalidArgument, "ref needs a valid id and machine_id, got %q and %q", ref.GetId(), ref.GetMachineId())
	}
	return nil
}

// grantMode maps a wire mode to the tracker's.
func grantMode(m corev1alpha1.GrantMode) (subject.Mode, error) {
	switch m {
	case corev1alpha1.GrantMode_GRANT_MODE_ACTIVE:
		return subject.Active, nil
	case corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET:
		return subject.MigrationTarget, nil
	}
	return 0, status.Errorf(codes.InvalidArgument, "grant mode %v is not allowed", m)
}

// wireMode maps the tracker's mode to the wire's.
func wireMode(m subject.Mode) corev1alpha1.GrantMode {
	if m == subject.MigrationTarget {
		return corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET
	}
	return corev1alpha1.GrantMode_GRANT_MODE_ACTIVE
}

// unavailable is a transient failure.
func unavailable(format string, args ...any) error {
	return status.Errorf(codes.Unavailable, format, args...)
}

// use checks that the holder ref may act and loads its record. The caller
// holds ref's lock.
func (s *Server) use(ref *machinev1alpha1.MachineRef) (*vmstate.Record, error) {
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	s.mu.Lock()
	err := s.tracker.Use(ref.GetMachineId(), ref.GetId(), ref.GetEpoch())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	rec, err := s.load(ref.GetId())
	if errors.Is(err, vmstate.ErrNoRecord) {
		return nil, status.Errorf(codes.NotFound, "machine %s not found", ref.GetId())
	}
	if err != nil {
		return nil, unavailable("reading machine %s: %v", ref.GetId(), err)
	}
	if rec.Ref.MachineID != ref.GetMachineId() {
		return nil, eristatus.Conflict("machine %s belongs to machine_id %s", ref.GetId(), rec.Ref.MachineID)
	}
	return rec, nil
}

// adopt reconciles the records with the units after a start: a unit
// without a record is killed; a machine being powered off gets its stop
// again. A record whose unit is gone reads as TERMINATED. A record that
// does not load is logged and skipped, and its unit kept.
func (s *Server) adopt(ctx context.Context) error {
	ids, err := s.store.IDs()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, id := range ids {
		rec, err := s.store.Load(id)
		if errors.Is(err, vmstate.ErrNoRecord) {
			// A directory without a record: a Create that crashed before
			// its first save, or a Delete that crashed midway.
			_ = s.cfg.Launcher.Kill(ctx, id)
			_ = os.RemoveAll(s.scratchDir(id))
			_ = s.store.Remove(id)
			continue
		}
		// A record that does not load is left as it is, its VM too: one
		// machine does not keep the others from being adopted.
		known[id] = true
		if err := s.dropRelayConfig(ctx, id); err != nil {
			s.log.Error("a relay's configuration, with the host's key, may be left in the machine's directory", "id", id, "error", err)
		}
		if err != nil {
			s.log.Error("skipping a machine whose record does not load", "id", id, "error", err)
			continue
		}
		s.indexAttempts(rec)
		spec, err := rec.MachineSpec()
		if err != nil {
			s.log.Error("skipping a machine whose spec does not load", "id", id, "error", err)
			continue
		}
		// The VMM reads the firmware at every reboot: through the link, from
		// this server's --firmware, which may have moved since.
		if err := link(s.store.Dir(id), firmwareFile, s.cfg.Firmware); err != nil {
			s.log.Error("linking the firmware", "id", id, "error", err)
		}
		if rec.Created && rec.Mode == subject.Active && spec.GetPower() == machinev1alpha1.Power_POWER_OFF && rec.Standstill == nil {
			// The stop goes on towards the deadline its first POWER_OFF set.
			s.startBackground("stop/"+id, func(ctx context.Context) { s.powerOff(ctx, id) })
		}
		s.resume(ctx, rec)
		if rec.Created {
			if st, err := s.cfg.Launcher.Status(ctx, id); err == nil {
				s.noteExit(id, st)
				if st.State == launcher.Running {
					s.startBackground("firmware/"+id, func(ctx context.Context) { s.checkFirmware(ctx, id) })
					// The clock bound of its VMM was lost with the server that
					// started it: bounded again from its events (uptime.go).
					if _, err := s.uptime(id); err != nil {
						s.log.Warn("reading the event monitor", "id", id, "error", err)
					}
				}
			}
		}
	}
	units, err := s.cfg.Launcher.List(ctx)
	if err != nil {
		return err
	}
	for _, u := range units {
		// A relay unit is its machine's.
		id, m := u.ID, u.ID
		if r, ok := launcher.RelayOf(id); ok {
			m = r
		}
		switch {
		case known[m]:
		case u.Stamp != s.cfg.StateDir:
			// Not this state directory's: another daemon's, or an earlier
			// version's (no stamp). Never killed.
			s.log.Warn("leaving a unit without a record that another state directory started", "unit", id, "stamp", u.Stamp)
		default:
			s.log.Warn("killing a unit without a record", "unit", id)
			// One with a thread left in the kernel ends with that.
			if err := s.cfg.Launcher.Kill(ctx, id); errors.Is(err, launcher.ErrLeft) {
				s.log.Warn("killing a unit without a record", "unit", id, "error", err)
			} else if err != nil {
				return err
			}
		}
	}
	return nil
}

// checkFirmware warns when machine id's VM boots its firmware from an
// absolute path rather than firmware.fd: a VM created by an earlier
// version, whose config the link does not change. It reboots only while
// that path exists. The VMM's own config is the only record of it, so
// this asks the VMM (vm.info), in the background, once per adopt; a VMM
// that does not answer is left alone.
func (s *Server) checkFirmware(ctx context.Context, id string) {
	info, err := s.client(id).Info(ctx)
	if err != nil {
		s.log.Debug("reading the VM config for its firmware", "id", id, "error", err)
		return
	}
	fw := info.Config.Payload.Firmware
	if fw == "" || fw == firmwareFile {
		return
	}
	_, serr := os.Stat(fw)
	s.log.Warn("the machine's VM boots its firmware from an absolute path, as an earlier version configured it, not from firmware.fd: it reboots only while that path exists; recreate the machine, or migrate it offline, to boot from the link (a live migration keeps the VM config)", "id", id, "firmware", fw, "exists", serr == nil)
}

// failedPrecondition refuses a call the machine's state does not allow.
func failedPrecondition(format string, args ...any) error {
	return status.Errorf(codes.FailedPrecondition, format, args...)
}

// statusOr is err when it carries a gRPC status (a RESOURCE_EXHAUSTED
// scratch disk, say), and UNAVAILABLE otherwise.
func statusOr(err error, format string, args ...any) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return unavailable(format, args...)
}
