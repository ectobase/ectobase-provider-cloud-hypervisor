// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package vmstate is the provider's durable state under its state
// directory:
//
//	<root>/node.json              the epoch tracker: every subject's state
//	<root>/promotions.json        the promoted migration targets' evidence
//	<root>/lock                   the daemon's lock (runtime)
//	<root>/vm/<id>/state.json     a machine's record
//	<root>/vm/<id>/...            its VMM's working directory: sockets,
//	                              config disk, the firmware link, device
//	                              links
//
// Every file is written atomically (a temporary file, fsync, rename, fsync
// of the directory) with mode 0600; directories are 0700.
package vmstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

// RecordVersion is the version of state.json this package writes.
const RecordVersion = 1

// ErrNoRecord: the machine has no record.
var ErrNoRecord = errors.New("vmstate: no record")

// idPattern is what an id, a machine id or a device name may be: each
// names a directory, a unit or a file.
var idPattern = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9][A-Za-z0-9._-]{0,%d}$`, MaxIDLen-1))

// MaxIDLen is the longest id, machine id or device name.
const MaxIDLen = 63

// ValidID reports whether s may be an id, a machine id or a device name.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Ref names a machine: its instance id, its stable machine id and epoch.
type Ref struct {
	ID        string `json:"id"`
	MachineID string `json:"machineID"`
	Epoch     int64  `json:"epoch"`
}

// Booting is a vm.boot in progress.
type Booting struct {
	// EventsFrom is the number of events.json records before the call, or -1
	// when the file did not tell: its events prove nothing then.
	EventsFrom int `json:"eventsFrom"`
}

// Record is a machine's durable record.
type Record struct {
	Version int          `json:"version"`
	Ref     Ref          `json:"ref"`
	Mode    subject.Mode `json:"mode"`
	// Spec is the machine's spec as protojson: resources, hostname and user data as
	// created, the desired power, and the attached interfaces and volumes.
	// A volume never carries a connection (refused), so no credential is
	// stored.
	Spec json.RawMessage `json:"spec"`
	// Boot is the boot volume: the first volume CreateMachine named. It
	// can't be detached.
	Boot string `json:"boot,omitempty"`
	// Guest is what the guest relies on for as long as its VMM runs, also if the host's
	// migration group changes: a checksum of what KVM made of the CPU when the VMM started, and
	// of the VMM's version. "" if the host had no group.
	Guest string `json:"guest,omitempty"`
	// Created: vm.create and the cold-plugged nets are done.
	Created bool `json:"created,omitempty"`
	// Booted: the VM has booted once. A repeated CreateMachine boots a
	// machine that is not, while its power is POWER_ON.
	Booted bool `json:"booted,omitempty"`
	// Booting: a vm.boot was sent whose outcome is not known yet. It is
	// written before the call, which on dead storage outlives its timeout and
	// this process.
	Booting *Booting `json:"booting,omitempty"`
	// BootWaits: the last boot asked for was not sent, as a disk may have
	// requests outstanding from before.
	BootWaits bool `json:"bootWaits,omitempty"`
	// StopDeadline is when a POWER_OFF in progress stops the VM
	// (vm.shutdown) if the guest has not powered off by then. The first
	// POWER_OFF sets it and POWER_ON clears it, so a repeated POWER_OFF or
	// a restart keeps the first deadline.
	StopDeadline time.Time `json:"stopDeadline,omitzero"`
	// HardStop: the hard stop of a POWER_OFF began (vm.shutdown, then the
	// VMM's kill), written before it did. Until the VM is gone the guest is
	// never booted or resumed.
	HardStop bool `json:"hardStop,omitempty"`
	// Detaching are the VMM ids of the devices being hot-removed: the spec
	// keeps each until the guest ejected it.
	Detaching []string `json:"detaching,omitempty"`
	// VolumeOrder is the highest order of a DetachVolume, written before
	// anything else is done for it: an AttachVolume with a lower one was sent
	// before, and is refused.
	VolumeOrder uint64 `json:"volumeOrder,omitempty"`
	// DetachedInterfaces are the attachment_ids that a DetachInterface named, each
	// written before anything else is done for it: an AttachInterface of one was sent
	// before, and is refused. They go with the record.
	DetachedInterfaces []string `json:"detachedInterfaces,omitempty"`
	// Attaching are the devices being hot-plugged: the attachment_id by the
	// VMM id. Each is written before the device is plugged and goes once the
	// spec has the interface or volume: after a crash between the two, it says
	// whose device the VMM has.
	Attaching map[string]string `json:"attaching,omitempty"`
	// DriverWatches are observations of live adds, by VMM device id.
	DriverWatches map[string]DriverWatch `json:"driverWatches,omitempty"`
	// DriverHistory is a position in the monitor at boot or promotion,
	// advanced on hot plugs. Zero on old records and when history is lost.
	DriverHistory chapi.EventPosition `json:"driverHistory,omitzero"`
	// DriverBoots is the number of booted events that must reach the
	// monitor before a new add can be distinguished from an older boot.
	DriverBoots int `json:"driverBoots,omitempty"`
	// VMM is the VMM that opened Disks, as its ping names it.
	VMM string `json:"vmm,omitempty"`
	// Disks are how the VMM opened the volumes, by VMM id, each written before
	// it did: at the boot, at a hot-plug, or at a target's promotion.
	Disks map[string]Disk `json:"disks,omitempty"`
	// Migration is the source's latest migration attempt.
	Migration *Migration `json:"migration,omitempty"`
	// Attempts are the source's other migration attempts, by attempt id:
	// the tombstones CancelMigration left for attempts it never started, and
	// the attempts Migration held before (with their outcomes). They go with
	// the record, at DeleteMachine: the source epoch is retired.
	Attempts map[string]*Attempt `json:"attempts,omitempty"`
	// Standstill: a failed send left the guest's vCPUs stopped. It is written
	// before anything is done about it, and goes once the guest runs again or
	// the VM ended.
	Standstill *Standstill `json:"standstill,omitempty"`
	// Receive is the target's prepared migration.
	Receive *Receive `json:"receive,omitempty"`
}

// DriverWatch keeps the event position from before a hot plug. A guest
// can activate the device before the call that added it returns.
type DriverWatch struct {
	// An empty attachment marks a removal. A zero From then says the
	// slot's events cannot be attributed again until a fresh boot.
	AttachmentID string              `json:"attachmentID"`
	From         chapi.EventPosition `json:"from"`
	// Confirmed is the host monotonic time of the first successful add.
	Confirmed time.Duration `json:"confirmedNanos,omitempty"`
}

// Removal reports whether this position guards against a previous
// occupant's events, even when the removal position itself is unknown.
func (w DriverWatch) Removal() bool { return w.AttachmentID == "" }

// Migration is a source's migration attempt.
type Migration struct {
	// AttemptID names the attempt (MigrateRequest.attempt_id).
	AttemptID string `json:"attemptID,omitempty"`
	// Phase is a machinev1alpha1.MigrationPhase name.
	Phase          string `json:"phase"`
	TargetEndpoint string `json:"targetEndpoint"`
	Message        string `json:"message,omitempty"`
	// CancelRequested: CancelMigration asked CH to stop it.
	CancelRequested bool `json:"cancelRequested,omitempty"`
	// EventsFrom is the number of events.json records before the send.
	EventsFrom int `json:"eventsFrom"`
}

// Disk is how the VMM opened a volume.
type Disk struct {
	// Direct: O_DIRECT, past the host's page cache.
	Direct bool `json:"direct,omitempty"`
	// BlockDevice: on what is known to be a block device.
	BlockDevice bool `json:"blockDevice,omitempty"`
}

// Standstill is a guest that stands still after a failed send.
type Standstill struct {
	// Since is when the send's pause stopped the vCPUs.
	Since time.Time `json:"since"`
}

// Attempt is a source's migration attempt other than its latest: a
// tombstone (Phase CANCELLED, never started), or an earlier attempt with
// its outcome.
type Attempt struct {
	// Phase is a machinev1alpha1.MigrationPhase name: a terminal one.
	Phase          string `json:"phase"`
	TargetEndpoint string `json:"targetEndpoint"`
	Message        string `json:"message,omitempty"`
}

// Receive is a target's prepared migration.
type Receive struct {
	// Endpoint carries the one-time token: state.json is 0600.
	Endpoint string    `json:"endpoint"`
	Expires  time.Time `json:"expires"`
	// Outcome is "", or the receive's terminal event.
	Outcome string `json:"outcome,omitempty"`
	// Claimed: a source presented the token (the target relay recorded
	// it), so it is spent; it is never routed again.
	Claimed bool `json:"claimed,omitempty"`
	// AttemptID is the migration attempt the receive is bound to
	// (PrepareMigrationRequest.attempt_id): its relay admits a source of
	// that attempt only, and Promote names it.
	AttemptID string `json:"attemptID,omitempty"`
	// State is the receive past its transfer: "" while it is prepared or
	// receiving, then ReceivedPaused, Promoting, Promoted, or Lost.
	State string `json:"state,omitempty"`
}

// The receive states (Receive.State), the ERI's MigrationReceiveState
// past the transfer.
const (
	// ReceivedPaused: the VMM holds the received guest, paused (the target
	// relay recorded it before the source heard so).
	ReceivedPaused = "ReceivedPaused"
	// Promoting: a Promote persisted its intent; the resume is issued or
	// not yet.
	Promoting = "Promoting"
	// Promoted: the guest runs here; the machine is ACTIVE.
	Promoted = "Promoted"
	// Lost: the VMM ended before the promotion, and the received guest
	// with it.
	Lost = "Lost"
)

// MachineSpec decodes the record's spec.
func (r *Record) MachineSpec() (*machinev1alpha1.MachineSpec, error) {
	spec := &machinev1alpha1.MachineSpec{}
	if err := protojson.Unmarshal(r.Spec, spec); err != nil {
		return nil, fmt.Errorf("record %s: spec: %w", r.Ref.ID, err)
	}
	return spec, nil
}

// SetMachineSpec encodes spec into the record.
func (r *Record) SetMachineSpec(spec *machinev1alpha1.MachineSpec) error {
	data, err := protojson.Marshal(spec)
	if err != nil {
		return err
	}
	r.Spec = data
	return nil
}

// Store is the state directory.
type Store struct {
	root string
	mu   sync.Mutex // node.json and promotions.json
}

// Open opens (creating) the state directory at root.
func Open(root string) (*Store, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("state directory %q is not absolute", root)
	}
	if err := os.MkdirAll(filepath.Join(root, "vm"), 0o700); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

// Root is the state directory.
func (s *Store) Root() string { return s.root }

// Dir is machine id's directory, the working directory of its VMM. It
// panics on an id that ValidID refuses: callers check ids first.
func (s *Store) Dir(id string) string {
	if !ValidID(id) {
		panic(fmt.Sprintf("vmstate: invalid machine id %q", id))
	}
	return filepath.Join(s.root, "vm", id)
}

// checkID refuses an id that ValidID refuses.
func checkID(id string) error {
	if !ValidID(id) {
		return fmt.Errorf("invalid machine id %q", id)
	}
	return nil
}

// Load reads machine id's record; ErrNoRecord when it has none.
func (s *Store) Load(id string) (*Record, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.Dir(id), "state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoRecord
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("record %s: %w", id, err)
	}
	if r.Version != RecordVersion {
		return nil, fmt.Errorf("record %s: version %d, want %d", id, r.Version, RecordVersion)
	}
	return &r, nil
}

// Save writes r, creating its directory.
func (s *Store) Save(r *Record) error {
	if err := checkID(r.Ref.ID); err != nil {
		return err
	}
	r.Version = RecordVersion
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := s.mkdir(r.Ref.ID); err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(s.Dir(r.Ref.ID), "state.json"), data)
}

// mkdir creates machine id's directory and, when it is new, fsyncs
// <root>/vm, so the directory survives a crash with the record in it.
func (s *Store) mkdir(id string) error {
	err := os.Mkdir(s.Dir(id), 0o700)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Join(s.root, "vm"))
}

// Remove deletes machine id's directory and everything in it, and fsyncs its
// parent: a power loss does not bring it back.
func (s *Store) Remove(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	dir := s.Dir(id)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

// IDs lists the machines with a directory, sorted.
func (s *Store) IDs() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "vm"))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && ValidID(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// nodeFile is node.json.
type nodeFile struct {
	Version  int                             `json:"version"`
	Subjects map[string]subject.SubjectState `json:"subjects"`
}

// LoadSubjects reads every subject's tracker state; none before the first
// SaveSubjects.
func (s *Store) LoadSubjects() (map[string]subject.SubjectState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(s.root, "node.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]subject.SubjectState{}, nil
	}
	if err != nil {
		return nil, err
	}
	var n nodeFile
	if err := json.Unmarshal(data, &n); err != nil {
		return nil, fmt.Errorf("node.json: %w", err)
	}
	if n.Version != 1 {
		return nil, fmt.Errorf("node.json: version %d, want 1", n.Version)
	}
	if n.Subjects == nil {
		n.Subjects = map[string]subject.SubjectState{}
	}
	return n.Subjects, nil
}

// HasSubjects reports whether node.json exists.
func (s *Store) HasSubjects() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := os.Stat(filepath.Join(s.root, "node.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// SaveSubjects writes every subject's tracker state.
func (s *Store) SaveSubjects(subjects map[string]subject.SubjectState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.MarshalIndent(nodeFile{Version: 1, Subjects: subjects}, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(s.root, "node.json"), data)
}

// TemporaryOf is the pattern of the temporary files that a WriteFileAtomic of the file name
// leaves beside it if the process dies in it.
func TemporaryOf(name string) string { return ".tmp-" + name + "-*" }

// WriteFileAtomic writes data to path with mode 0600: a temporary file in
// the same directory, fsynced, renamed over path, and the directory
// fsynced, so a crash leaves the old or the new content.
func WriteFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, TemporaryOf(filepath.Base(path)))
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir fsyncs the directory dir.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// Promotion is the durable evidence that a migration target reached
// Promoted: Promote of its machine, epoch and attempt answers OK after
// its record is gone (DeleteMachine) only with it.
type Promotion struct {
	MachineID string `json:"machineID"`
	Epoch     int64  `json:"epoch"`
	Attempt   string `json:"attempt"`
}

// promotionsFile is promotions.json: Promotion by machine id (instance).
const promotionsFile = "promotions.json"

func (s *Store) loadPromotions() (map[string]Promotion, error) {
	data, err := os.ReadFile(filepath.Join(s.root, promotionsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Promotion{}, nil
	}
	if err != nil {
		return nil, err
	}
	p := map[string]Promotion{}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", promotionsFile, err)
	}
	return p, nil
}

// SavePromotion records that machine id reached Promoted as p. A
// promotion of the same Machine at an older epoch is retired by it, and
// dropped.
func (s *Store) SavePromotion(id string, p Promotion) error {
	if err := checkID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.loadPromotions()
	if err != nil {
		return err
	}
	if all[id] == p {
		return nil
	}
	for other, q := range all {
		if q.MachineID == p.MachineID && q.Epoch < p.Epoch {
			delete(all, other)
		}
	}
	all[id] = p
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(s.root, promotionsFile), data)
}

// LoadPromotion is machine id's promotion evidence, if it has any.
func (s *Store) LoadPromotion(id string) (Promotion, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.loadPromotions()
	if err != nil {
		return Promotion{}, false, err
	}
	p, ok := all[id]
	return p, ok, nil
}
