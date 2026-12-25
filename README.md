# ectobase-provider-cloud-hypervisor

The cloud-hypervisor MachineRuntime of [ectobase](../ectobase). It is one
ERI server per host (MachineRuntime and Identity) that core's computelet
drives. Each machine runs as a cloud-hypervisor v55 VM in a systemd unit of
its own. It supports:

- create, delete and power;
- interface and volume hot-plug;
- the serial console through `Exec`;
- live migration over an mTLS relay that outlives the daemon: off by
  default and not qualified, because of a cloud-hypervisor 55 deadlock
  (docs/operations.md, "Known issue: the device_tree deadlock");
- offline migration (core's stop, release and advance).

It passes core's MachineRuntime conformance suite against real
cloud-hypervisor on `/dev/kvm`, and an end-to-end test moves a Ceph-backed
machine live, cancelled and offline between two NixOS VM hosts.

Design: `../docs/specs/2026-12-10-ectobase-provider-cloud-hypervisor-design.md`
(§9 is normative). The plan and the facts verified for it:
`../docs/plans/2026-12-10-ectobase-provider-cloud-hypervisor.md`.
Operating it: [docs/operations.md](docs/operations.md).

## The binaries

| Binary | What it is |
|---|---|
| `ectobase-ch-machineruntime` | The daemon, one per host, next to core's computelet. It serves ERI on a unix socket (mode 0600), runs the VMs in transient systemd units, and routes incoming live-migration streams on one TCP port. Its flags are in [docs/operations.md](docs/operations.md#ectobase-ch-machineruntime). |
| `ectobase-ch-relay` | One live migration's relay half. It is not a service: the daemon starts one per migration half, in a unit of its own, as `ectobase-ch-relay <vm dir>/relay.json`, and the relay removes that file once it has read it. Install it next to the daemon (`--relay`). |

## How a machine runs

- **A unit per VM.** The VM runs in `ectobase-vm-<id>.service`, in
  `ectobase-vms.slice` (`--unit-prefix`, `--slice`). It is a transient unit
  started over D-Bus with these settings:
  - `MemoryMax`: memory plus `--memory-overhead`;
  - `CPUQuota` and `CPUWeight` from `cpu_millis`;
  - `KillMode=mixed`, `RemainAfterExit=yes` and no restart;
  - systemd's sandboxing: `ProtectSystem=strict` but for the state and
    scratch directories, `NoNewPrivileges`, `DevicePolicy=closed` with
    `/dev/kvm`, `/dev/net/tun` and block devices
    ([operations](docs/operations.md#unit-sandboxing)).

  VMs outlive the daemon, and a restarted daemon re-adopts them by unit
  name. It never restarts a VM: a machine whose VMM is gone is reported
  `TERMINATED`, also after a host reboot, and `POWER_ON` answers
  `FAILED_PRECONDITION` for it ([operations](docs/operations.md#a-machine-whose-vmm-is-gone)).
  Core recovers a `TERMINATED` machine by itself, at a new
  epoch, once its host let go of the old one; the computelet no longer asks to
  power it on.
- **Capacity.** A new machine whose `EmptyDisk`s do not fit the scratch
  directory, or an `EmptyDisk` attached that does not, is
  `RESOURCE_EXHAUSTED`/`INSUFFICIENT_CAPACITY`, and leaves nothing
  behind. For a new machine the computelet places it elsewhere. A machine the host
  already has (a Create that a crash interrupted) answers the same; the
  computelet, finding it with GetMachine, reports
  `Ready=False/InsufficientCapacity` and retries
  ([operations](docs/operations.md#scratch-disks)).
- **A directory per VM.** `<state-dir>/vm/<id>/` is the VMM's working
  directory. It holds:
  - `state.json`, the record;
  - `api.sock`, `serial.sock` and `events.json` (the VMM's event monitor);
  - `config.img`;
  - `firmware.fd`, a link to `--firmware`;
  - one file per device (an `EmptyDisk`'s is a link into `--scratch-dir`).

  The VM config names every file relatively. A migration target's VMM
  receives the source's config unchanged and finds its own devices in its
  own directory.
- **Taps by descriptor.** The daemon opens a tap's queues and hands the
  descriptors to the VMM; it never passes the tap's name. So a migration
  target uses its own tap, whatever it is called.
- **The epochs.** The node-tier tracker of core's `eri/subject` is kept in
  `<state-dir>/node.json`, tombstones included. DeleteMachine removes the
  machine's directory but not its subject, so a deleted id is never created
  again, also one the host never had.

User data, devices, detach, restarts and live migration are described in
[docs/operations.md](docs/operations.md).

## Live migration in short

The target's `PrepareMigration` starts its VMM receiving, and a target
relay unit waiting for a one-time token. It returns the endpoint
`ch-migrate://<--migration-advertise>/<token>`. The source's `Migrate`
starts a source relay unit that takes the VMM's stream. That unit dials the
target's router port, which passes the connection to the target relay unit.
The two relays then speak TLS 1.3, each with its host's certificate of
`ectobase:migration` from its own cell's CA.

The source relay reads cloud-hypervisor's migration framing. Before it
forwards `Complete` it freezes the source VMM (cgroup v2 freezer) and
records the switchover in marker files. So neither a dying relay nor a
restarted daemon can let both hosts run the guest. The target relay
validates the stream, fails closed on anything it cannot follow, and
forwards the source's `Complete` as `CompletePaused`: the target receives
the guest paused, records that before the source hears of it, and runs it
only when a `Promote` of its attempt resumes it (paused receive,
experimental, for cloud-hypervisor v55.0.0 only). Outcomes come from
positive evidence only: the markers and the VMM's events, never an exit
status.

Not live-migratable, refused with `UNSUPPORTED`:
- a machine with an `EmptyDisk`. Core does not even try: `LiveRefusal`
  sends it Offline.
- a machine with a vhost-user-blk volume. qemu-storage-daemon loses a
  request in flight at the switchover (`make spike`, recorded).

Ceph volumes come from provider-ceph's krbd VolumePlugin as `block_path`s,
opened `O_DIRECT`. They live-migrate: cloud-hypervisor's virtio-blk drains
in-flight requests before the switchover, and the target may write once the
source's host let go of the volume (`make test-vm`).

## Development

Everything runs in the Nix dev shell (`nix develop`). It provides Go,
cloud-hypervisor 55.0, its firmware, the test guest (`nix/test-guest.nix`),
dosfstools, mtools, qemu, util-linux and golangci-lint. The ERI and
provider-ceph modules come from the Go module proxy at the commits `go.mod`
pins (`make bump-core REV=<core commit>` moves ERI). `make dev-workspace`
writes `../go.work`, which uses the sibling checkouts; `GOWORK=off` builds
without it.

```bash
nix develop -c make build vet lint
nix develop -c make test               # every test; the KVM and systemd ones skip, saying why, where those are missing
nix develop -c make test-integration   # the same, but fails instead of skipping without KVM or a user systemd manager
nix develop -c make test-vm            # the end-to-end test: two hosts, Ceph and krbd in NixOS VMs
nix develop -c make test-vm-paused-receive  # the paused receive across two hosts in NixOS VMs
nix develop -c make spike-krbd         # the gating spike: live migration with krbd disks in NixOS VMs
nix develop -c make spike              # the vhost-user-blk live-migration spike (recorded: it fails)
```

`make test` and `make test-integration` take `testargs`, for example
`testargs=-count=1`.

**Requirements.** The integration tests need `/dev/kvm`, the user's systemd
manager (`systemd --user`) with the cgroup v2 freezer, and unprivileged
user namespaces. They need no root:
- they run their VMs and relays as user units, each test host with a unit
  prefix and a slice of its own, stopped at its end;
- they re-execute themselves in a user and network namespace (`unshare`),
  where they may create the taps they hand to the VMMs.

The tests that need two hosts, krbd or root run in NixOS VM tests
(`nix/vmtest`): a Ceph node and two host nodes with nested KVM. The Go
binaries the dev shell builds run in them as root, because the VMs share
the host's `/nix/store`. The developer's host needs `/dev/kvm` and nested
virtualization only.

## Deployment

The example unit is
[deploy/systemd/ectobase-ch-machineruntime.service](deploy/systemd/ectobase-ch-machineruntime.service):
root on the system manager, `KillMode=process`, cgroup v2. The Helm chart
[deploy/helm/ectobase-provider-cloud-hypervisor](deploy/helm/ectobase-provider-cloud-hypervisor)
runs it as one Deployment per host. See [docs/operations.md](docs/operations.md) for
both, the flags, the host requirements and the operator procedures.

## Known gaps

- **Only systemd hosts.** The launcher has a systemd backend only; the
  cgroup-shim backend for systemd-less hosts (Talos, kind) does not exist
  yet.
- **No exit status in ERI.** A dead VMM's exit status is logged, and the
  machine is `TERMINATED`; the ERI `Machine` message has no field for it.
- **Nesting unit prefixes need distinct slices.** Two providers on one
  systemd manager need distinct prefixes and distinct slices. With prefixes
  that nest (`ectobase-vm-` and `ectobase-vm-x-`), the slice is what keeps
  one from stopping the other's units.
- **`node.json` grows with every machine ever deleted.** Its tombstones
  (released holder ids and target epochs) are never pruned: core's
  `eri/subject` tracker has no prune for the node tier yet. The daemon
  writes the file only when a subject changed, but each write rewrites it
  whole.
- **Scratch disks are ephemeral.** `EmptyDisk` contents are lost on offline
  migration and on recovery, and such machines never live-migrate.
- **vhost-user-blk volumes do not live-migrate**, until qemu-storage-daemon
  completes in-flight requests on `GET_VRING_BASE`. Core's `Auto` mode
  reaches Offline for them only after its prepare timeout (5 min).
- **cloud-hypervisor resumes the source when the answer to `Complete` is
  lost.** The relays work around it (the freeze and the markers), but a
  migration stuck there needs an operator. The draft upstream issue is
  `../docs/upstream/cloud-hypervisor-source-resumes-after-complete.md`
  (related: cloud-hypervisor#9208).
- **cloud-hypervisor leaves a guest standing still when its storage does not
  answer the switchover's pause.** The daemon repairs it once the storage
  answers (`docs/operations.md`, *A guest that stands still*).
- **A host whose storage does not answer may not finish a power off or a
  delete.** A thread of the VMM that is in the kernel then outlives its
  SIGKILL, and the machine stays `PENDING` until the storage answers or cuts
  the host off (`docs/operations.md`, *A power off while the storage does not
  answer*). Core goes on with a Fence.
- **The migration group is strict.** Any difference in CPU flags, the
  cloud-hypervisor version or the firmware splits the group.
- VF, vDPA and macvtap NICs, native volume connections (`connection`) and
  encryption at rest are refused with `UNSUPPORTED`.
- An interface's MTU is set by the VMM on the tap (`SIOCSIFMTU`). That
  needs `CAP_NET_ADMIN` in the tap's network namespace; the daemon runs as
  root, and the tests use no MTU.
- The image is not published yet (`make images` builds and loads it).
