# Operating ectobase-provider-cloud-hypervisor

What a host needs, what the daemon does with machines, devices and live
migration, and what an operator does when a migration gets stuck. The
design is in `../docs/specs/2026-12-10-ectobase-provider-cloud-hypervisor-design.md`
(§9 is normative).

## ectobase-ch-machineruntime

Run one per host, next to core's computelet: the computelet's
`--machine-runtime-endpoint` (core's chart: `computelet.flags.machine-runtime-endpoint`) is this `--endpoint`. The example unit is
[deploy/systemd/ectobase-ch-machineruntime.service](../deploy/systemd/ectobase-ch-machineruntime.service).

| Flag | Default | Meaning |
|---|---|---|
| `--endpoint` | `unix:///run/ectobase/eri/machine.sock` | the ERI socket (MachineRuntime and Identity), mode 0600 |
| `--state-dir` | `/var/lib/ectobase-ch` | `node.json`, and `vm/<id>/` per machine; at most 27 bytes (see *Short paths*) |
| `--scratch-dir` | `<state-dir>/scratch` | the machines' `EmptyDisk`s, allocated in full; best on a filesystem of its own (see *Scratch disks*) |
| `--scratch-reserve` | `0` (the larger of 64 MiB and 1 % of the filesystem) | bytes the `EmptyDisk`s leave free when `--scratch-dir` is on `--state-dir`'s filesystem; negative: none (see *Scratch disks*) |
| `--firmware` | (required) | OVMF-cloud-hypervisor's `CLOUDHV.fd`; resolved through symlinks at startup, and each VM's `firmware.fd` links to the result |
| `--cloud-hypervisor` | `cloud-hypervisor` on `PATH` | the v55 binary; resolved through symlinks at startup, and the VM units run the result |
| `--graceful-stop-timeout` | `60s` | POWER_OFF presses the ACPI power button, then stops the VM hard after this (`vm.shutdown`, then a kill). |
| `--memory-overhead` | `67108864` (64 MiB) | bytes added to a machine's memory for its unit's `MemoryMax` |
| `--vm-writable-paths` | (none) | comma-separated paths the VMMs may write besides the state and scratch directories: where file-backed `block_path` volumes live (see *Unit sandboxing*) |
| `--no-sandbox` | false | run the VM and relay units without systemd's sandboxing |
| `--systemd-user` | false | use the calling user's manager (development and tests only) |
| `--systemd-private` | false | reach the system manager over systemd's private socket, `/run/systemd/private` (root only), instead of the D-Bus system bus: for hosts without a D-Bus broker, such as kind nodes; the relays use the same socket |
| `--unit-prefix` | `ectobase-vm-` | the VM and relay units' names |
| `--slice` | `ectobase-vms.slice` | the VM and relay units' slice |
| `--relay` | `ectobase-ch-relay` next to this binary | the relay binary, an absolute path; checked only with live migration |
| `--migration-listen` | (required) | `host:port` of the router, the one port incoming migrations use |
| `--migration-advertise` | (required) | `host:port` other hosts dial; it must be in this host's certificate. A bare IPv6 host (`fd00::1:7461`, what `$(HOST_IP):<port>` renders on an IPv6 node) is bracketed |
| `--migration-ca` | (required) | PEM: the CAs of the hosts of all cells, core's `cell-ca.crt`. This file and the next three are read anew for every migration |
| `--migration-ca-number` | (none) | file with the number of that bundle, core's `number`. The daemon reports it to the computelet: a host behind its cell gets nothing new. Without it the daemon reports 0 |
| `--migration-cert`, `--migration-key` | (required) | PEM: this host's certificate, of the organization `ectobase:migration`, and its key, for both TLS server and client use |
| `--migration-token-ttl` | `10m` | how long a prepared target admits its source |
| `--disable-live-migration` | true | report no live migration and refuse PrepareMigration and Migrate; the `--migration-*` flags and `--relay` are then not needed, and a `--migration-*` flag given anyway is an error. True by default until live migration is qualified (see *Known issue: the device_tree deadlock*); qualification and reproduction environments pass `--disable-live-migration=false` |
| `--live-migration-min-uptime` | `10s` | Migrate refuses a new attempt, transiently (`FAILED_PRECONDITION`, which the computelet retries), while the guest has run less than this since its latest boot or reboot: a mitigation of the deadlock, not a fix (see *Known issue: the device_tree deadlock*). `0` turns it off |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error` |

`--help` prints every flag with its help and default. The `roll-forward`
subcommand is described in *A migration stuck RUNNING after Complete*.

## Deployment: systemd or Kubernetes

Both are supported. The example unit is
[deploy/systemd](../deploy/systemd/ectobase-ch-machineruntime.service). On
Kubernetes, the Helm chart
[deploy/helm/ectobase-provider-cloud-hypervisor](../deploy/helm/ectobase-provider-cloud-hypervisor)
runs the daemon as one Deployment per entry of `machineruntime.hosts`, the
hosts of core's `cell.hosts` (`launcher: systemd`, the only launcher):
privileged, on the host network (not its PID namespace: the daemon reaches
systemd over a socket and reads no host process), `/dev/kvm`,
`/dev/net/tun`, `/run/ectobase` (the ERI socket, shared with the computelet),
and the host's systemd: `machineruntime.systemdBus: system` mounts
`/run/dbus/system_bus_socket`, `private` mounts `/run/systemd/private`
and passes `--systemd-private` (kind nodes have no D-Bus broker).

The computelet finds the daemon at the chart's `machineruntime.flags.endpoint`,
`unix:///run/ectobase/eri/machine.sock`. Core's chart defaults its computelet
to `unix:///run/ectobase/machine-runtime.sock`: set core's
`computelet.flags.machine-runtime-endpoint` to
`unix:///run/ectobase/eri/machine.sock`. Both charts mount the host's
`/run/ectobase`.

The pod:
- **probes** run `ectobase-ch-machineruntime probe` on the ERI socket.
  Startup (up to 5 minutes, while the daemon adopts its VMs) and liveness
  call Identity.GetInfo: they pass while the daemon answers and never ask
  the systemd manager, so a slow or stuck manager does not restart the pod.
  Readiness (`--ready`) calls Identity.Probe, which lists the units with a
  2 s deadline and answers not ready when the manager is slower; one such
  check runs at a time however many probes wait. A pod restart touches no
  VM.
- **resources** are `machineruntime.resources` (both containers). The VMs
  run in the host's units, outside the pod: an OOM kill of the daemon stops
  none.
- **seccomp** is `RuntimeDefault` for the pod. The init container runs as
  root without privileges or capabilities, read-only, under it. The daemon
  stays privileged (it opens the host's taps and devices and starts units),
  and a privileged container always runs without seccomp.

The VM and relay units run on the host, so what they open must exist at
the same path on the host. The image carries a host bundle; its init
container (`ectobase-ch-install-host`) copies it to the host:
- `/opt/ectobase/<hash>-<name>/` per part (`<hash>`: 12 hex digits of the
  SHA-256 of the part's Nix store path): cloud-hypervisor with the
  libraries it needs (libc, libgcc_s, libzstd and the loader; its
  interpreter and rpath point into its directory, so it runs on hosts
  without Nix), the firmware `FV/CLOUDHV.fd`, and the relay. A directory is
  installed once and never changed: a new version lands beside the old
  one, which running VMs keep using. The image's entrypoint passes
  `--cloud-hypervisor`, `--firmware` and `--relay` at these paths.
- `--state-dir`, created 0700, mounted at its own path. `--scratch-dir`, a
  hostPath the kubelet creates 0755, is made 0700 by the daemon at
  startup.

The init container also removes what earlier versions left in
`/opt/ectobase`:
- a copy an interrupted run left (`.<name>.XXXXXX`), once it is 10 minutes
  old;
- an earlier bundle directory (named `<hash>-<name>`, or a Nix store name,
  as before) that is not the image's and that nothing names: no transient
  unit file in the host's `/run/systemd/transient` (each VM and relay
  unit's `ExecStart=`, mounted read-only), and, under `--state-dir`'s
  `vm/`, no symlink's target (the `firmware.fd` links) and no `.json` file.
  A directory a VM runs from or boots from is kept until that VM is gone
  (its firmware until the restarted daemon relinks `firmware.fd`: the next
  pod start removes it). Other directories in `/opt/ectobase` are left
  alone. Run one release of the chart per host: two releases of different
  versions would each remove the other's bundle whenever no unit names it.

**The certificates for live migration.** Install the chart in the namespace of
core's cell release. With `disable-live-migration: false` each pod mounts two
objects of it:
- the Secret `ectobase-migration-<host>`, with the host's own certificate and key
  (`tls.crt`, `tls.key`), which core's chart has cert-manager issue from the
  cell's CA;
- the ConfigMap `ectobase-central-trust`, in which core's broker keeps the CAs of
  all cells (`cell-ca.crt`) and the number of that bundle (`number`).

Nothing is copied to the host and nothing needs a restart: the daemon reads the
files when it prepares or starts a migration, and hands their content to the relay.
A migration in progress keeps what it started with. While a file is missing or
cannot be used, the host migrates nothing live, the daemon logs why, and reports
the number 0; core then takes the host as not ready once its cell counts on a
bundle. The daemon still serves the VMs that the host has.

The migration router listens on `machineruntime.migrationPort` (7461) on
every address of either family (`:7461`); `--migration-advertise`
defaults to the node's IP and that port (an IPv6 node's IP is bracketed by
the daemon).

## ectobase-ch-relay

```
ectobase-ch-relay <vm dir>/relay.json
```

It takes no flags. The daemon writes `relay.json` (mode 0600) into the VM's
directory and starts the relay in a transient unit,
`<prefix><id>:relay.service` (for example `ectobase-vm-m1:relay.service`),
in the VMs' slice, with that directory as its working directory. The file
has:
- the role (source or target);
- the host's certificate and key for migrations and the CAs, as they were when
  the migration started;
- the machine and its epoch;
- for a source, the target's endpoint and the VMM's unit, which it freezes;
- for a target, the token's hash and its expiry.

The relay removes the file as soon as it has read it, as the host's key is in it. If no
relay takes it, the daemon removes it: at once, or, if the daemon died in between, at its
next start.

`:` is in no machine id, so a relay unit's name is never another machine's
VM unit. Install the relay next to the daemon, or name it with `--relay`.

## Host requirements

- **cgroup v2, and its freezer through systemd.** systemd must run on the
  unified hierarchy (no hybrid or legacy v1 mode; Linux 5.2 or later). A
  source relay freezes its VMM's unit (`FreezeUnit`) before the migration's
  switchover. The example unit has `AssertControlGroupController=v2`. The
  daemon checks the freezer at startup (see *The freezer check*).
- **root, on the system manager.** The daemon starts units over D-Bus,
  opens the host's taps (`CAP_NET_ADMIN`), and its VMMs use `/dev/kvm`.
  Root's manager is also what lets the relay units' `OOMScoreAdjust=-1000`
  take effect. A user manager cannot lower a score below its own and leaves
  it as it is, so `--systemd-user` is for development and tests. In a
  privileged pod, mount the host's `/run/dbus/system_bus_socket`
  (or, with `--systemd-private`, `/run/systemd/private`),
  `/dev/kvm`, `/dev/net/tun`, the state directory and the scratch
  directory, and use the host's network namespace. **The paths must be the
  host's.** The units run on the host, under the host's systemd, in the
  host's mount namespace, not the container's: the cloud-hypervisor binary
  (`--cloud-hypervisor`, as resolved), the relay (`--relay`), the firmware
  (`--firmware`, as resolved), `--state-dir` and `--scratch-dir` must exist at the same paths on the host as in the container (for
  example a hostPath mount of `/nix/store` or `/opt/ectobase` at the same
  path). A path that exists only in the container makes every VM unit
  fail to start.
- **`/dev/kvm`**, readable and writable by root.
- **cloud-hypervisor 55.** The daemon uses `vm.cancel-migration`, the serial
  socket's output buffer and `--guest-shutdown-action shutdown-vm`; v52 has
  none of them. cloud-hypervisor migrates from the two previous versions
  ("n-2"), not backwards. The migration group includes the version, so core
  pairs only hosts of one version.
- **OVMF firmware**: `OVMF-cloud-hypervisor`'s `CLOUDHV.fd` (`--firmware`).
  Its digest is part of the migration group.
- **`dosfstools` and `mtools`** on the daemon's `PATH`. They build the
  config disk (`mkfs.vfat`, `mmd`, `mcopy`).
- **`KillMode=process`** on the daemon's own unit. A stop or restart of the
  daemon then touches nothing but its own process. The VMs and relays live
  in their own units anyway.
- **Short paths.** Unix socket paths are limited to 107 bytes, and the
  daemon dials `<state-dir>/vm/<id>/migrate.sock` with ids of up to 63
  characters. So `--state-dir` can be at most 27 bytes; the daemon refuses
  a longer one at startup.
- **Two providers on one manager** need distinct `--unit-prefix`es *and*
  distinct `--slice`s. A daemon kills the units with its prefix that it has
  no record of, and prefixes can nest (`ectobase-vm-` and `ectobase-vm-x-`
  both name `ectobase-vm-x-a.service`). A daemon only lists, stops or kills
  units in its own slice.

## Unit sandboxing

The VM and relay units run under systemd's sandboxing:
- `NoNewPrivileges=yes`, `ProtectHome=yes`, `ProtectKernelTunables=yes`,
  `ProtectKernelModules=yes`, `ProtectControlGroups=yes`,
  `RestrictSUIDSGID=yes`, `LockPersonality=yes`, `RestrictRealtime=yes`;
- `ProtectSystem=strict`: the file system is read-only, but for
  `ReadWritePaths=`: for a VMM, `--state-dir`, `--scratch-dir` and
  `--vm-writable-paths`; for a relay, `--state-dir` (its markers). `/dev`,
  `/proc` and `/sys` keep their own rules. A VMM still connects to the
  vhost-user sockets wherever they are, and reads the firmware and its
  binary.
- `DevicePolicy=closed`: a VMM opens `/dev/kvm`, `/dev/net/tun` and the
  block devices (`DeviceAllow=block-* rw`: a krbd mapping, a disk), besides
  the standard pseudo devices; a relay none.

A **file-backed `block_path`** must be under one of the writable paths,
or the guest cannot write it: name its directory in `--vm-writable-paths`.
Block devices need nothing, as long as their driver was loaded first.

**Load `rbd` at boot on a host with krbd volumes.** systemd resolves
`block-*` when the unit starts: it allows the major numbers of the block
drivers then listed in `/proc/devices`, and a running unit's list does
not grow. A VM started before `rbd.ko` was loaded therefore cannot open a
krbd device mapped later: the VMM's open fails with `EPERM`, and an
AttachVolume of that volume fails. The same holds for any block driver
loaded after the VM started (`nbd`, for one). List `rbd` in
`modules-load.d` (or load it before the daemon starts). With the
sandbox on, the daemon warns at startup when `/sys/module/rbd` does not
exist ("the rbd kernel module is not loaded"); it does not refuse to
start, as not every host uses krbd. A VM that already started without it
gets the driver only in a new unit: recreate it, or migrate it to
another host. `--no-sandbox` has no device list.

Left out, and why:
- `PrivateTmp`: it would hide a state directory, or a file-backed volume,
  under `/tmp` (the integration tests keep theirs there).
- `PrivateDevices`: it gives the unit a private `/dev` with the pseudo
  devices only, without `/dev/kvm`, `/dev/net/tun` or any block device;
  `DevicePolicy` confines the devices instead. It is not what keeps a
  hot-plugged krbd device out: `DeviceAllow=block-*` is resolved when the
  unit starts (see *Load `rbd` at boot*).
- `PrivateUsers`, `CapabilityBoundingSet`: the VMM opens root's devices and
  sets a tap's MTU (`CAP_NET_ADMIN`).
- `SystemCallFilter`, `MemoryDenyWriteExecute`, `RestrictAddressFamilies`,
  `RestrictNamespaces`: cloud-hypervisor installs its own seccomp filters
  per thread; these are untested with it.

On a user manager (`--systemd-user`, the integration tests), sandboxing
gives each unit a user namespace of its own. The tests run their relay
units unsandboxed, because their relay enters the tests' network
namespace (`nsenter`), which it cannot from there; `make test-vm` runs both
sandboxed, as root. `--no-sandbox` turns it all off.

## The state directory

The daemon guards the state directory, because adopting the wrong one
would kill every VM on the host:
- **One daemon per state directory.** It holds `<state-dir>/lock`
  (`flock`) while it runs; a second daemon on the same directory refuses
  to start.
- **One daemon per endpoint.** It refuses to start when the `--endpoint`
  socket still answers (another daemon serves it). A socket that does not
  answer is stale and replaced. It checks the socket before it touches
  a unit, and takes it once it is up, so the socket answers as soon as it
  exists.
- **Units are stamped.** Every VM, relay and freezer-check unit carries
  the state directory that started it in its `Description`
  (`ectobase VM <id> @stamp=<state-dir>`). At startup the daemon kills a
  unit it has no record of only when the unit carries its own stamp; it
  logs and leaves the others, and never replaces a unit stamped with
  another state directory. Units of an earlier version carry no stamp and
  are left too; stop one by hand when nothing needs it.
- **A state directory without `node.json` while units run is refused.**
  With units of its prefix in its slice and no `node.json`, the state
  directory is not theirs: `--state-dir` changed, was emptied, or its
  filesystem is not mounted. The daemon refuses to start and names the
  units. A new state directory without units gets an empty `node.json` at
  the first start. Fix the mount or the flag; never delete `node.json` to
  get past the refusal, as it holds the epochs (tombstones included) that
  keep stale callers stale.

### What stays, and who removes it

This is the machine runtime's part of core's guide *Who cleans up what*
(`docs/cleanup.md`). What is below in bold has no end of its own.

| State | Removed when, and by whom | If it stays |
|---|---|---|
| VM unit, relay unit, the directory `vm/<id>` and the scratch disks of a machine | by the daemon, at `DeleteMachine`. A delete that was cut off is finished when core repeats it, or when the daemon starts | a machine that the cell does not know is named in the Host's `foreignMachines`, and an operator ends it: core's guide *Operating a cell* |
| Unit with this daemon's stamp and without a record | by the daemon, at its start | – |
| Unit without a stamp, or with another directory's | **stays until an operator stops it.** The daemon only logs it | stop it when nothing needs it |
| **Epochs of a machine in `node.json`**, with the ids of all that were deleted | never, also not after a reboot. The file grows with every machine that the host ever had, and is written anew at each change | nothing to do. Never delete the file while a unit runs |
| **Entry in `promotions.json`** for a machine that migrated live to this host | when the same Machine migrates to this host again. Else never | as above: one short entry for each such Machine |
| Earlier versions in `/opt/ectobase` | by the chart's init container, once no VM uses them | *Deployment* |
| Temporary files `.tmp-*` in the state directory, after a power cut while one was written | **stay until an operator deletes them.** Those in a machine's directory go with it | safe to delete while the daemon is stopped |

## User data: the config disk

Every machine gets `config.img`, a deterministic 2 MiB vfat image, attached
read-only as the last virtio-blk device. A migration target and a
recreation build it again from the spec. Its format follows the user data
(the spec's `ignition` bytes, at most 1 MiB):

- **Ignition JSON** (an object whose `ignition` object has a `version`
  string) goes on an **OpenStack config drive**:
  - the label is `config-2`;
  - `openstack/latest/user_data` holds the bytes, verbatim;
  - `openstack/latest/meta_data.json` holds `uuid` and `hostname`.
- **Anything else** (cloud-config, a script, nothing) goes on a **NoCloud
  seed**:
  - the label is `cidata`;
  - `user-data` holds the bytes, verbatim;
  - `meta-data` holds `instance-id` and `local-hostname`.

The instance id and the hostname are the machine id, which stays the same
across epochs.

**Guest platform settings.** The guest must look for the matching source:
- Ignition (Flatcar, Fedora CoreOS) with the platform `openstack`
  (`ignition.platform.id=openstack` on the kernel command line, or the
  image's OpenStack variant);
- cloud-init with its `NoCloud` datasource, or `ConfigDrive` for an
  Ignition-formatted config.

There is no metadata service.

## The guest

- The VM boots `--firmware` (UEFI), through `firmware.fd` in its
  directory: cloud-hypervisor reads the firmware again at every reboot,
  and a restarted daemon points the link at its own `--firmware`, so an
  upgrade that moves the firmware (a new store path, the old one
  collected) does not break a guest's reboot. A VM created by a version
  before the link boots the absolute path instead (see *Upgrading from a
  version without `firmware.fd`*). The volumes are attached in
  `boot_order` (those without one after the rest, in the spec's order),
  which the firmware follows. The first volume CreateMachine named is the
  boot volume, which cannot be detached; a hot-plugged volume never is.
- The serial port is the console that `Exec` streams; the virtio console is
  off. Guests should log to `ttyS0`. One `Exec` session per machine at a
  time; a second gets `FAILED_PRECONDITION`.
- POWER_OFF presses the ACPI power button. A guest without a handler for it
  is stopped after `--graceful-stop-timeout`, hard if need be (*A power off
  while the storage does not answer*). A guest that powers itself
  off leaves its VMM running and the machine `STOPPED`.
- Guest memory is shared (vhost-user devices need it), and it is charged to
  the VM's unit as shmem.

## Devices

Every device is a file in the VM's directory, named by its slot, which the
VM config names relatively:

| Spec | File | Device |
|---|---|---|
| firmware | `firmware.fd`, a link to `--firmware` (as resolved at startup) | the UEFI payload; read at every boot and reboot |
| tap interface | (none) | virtio-net on the tap's descriptors |
| vhost-user interface | `if-<name>.sock`, a link to the NetworkPlugin's socket | vhost-user-net |
| `block_path` volume | `vol-<name>.blk`, a link to the block device or file | virtio-blk, `O_DIRECT` for a block device, or a path the runtime cannot see |
| `vhost_user_blk_socket` volume | `vol-<name>.sock`, a link to the VolumePlugin's socket | vhost-user-blk |
| `empty_disk` volume | `vol-<name>.img`, a link to `<scratch-dir>/<id>/vol-<name>.img` | virtio-blk |

- **Taps are passed by descriptor.** A tap interface's device names a tap
  the NetworkPlugin created (multi-queue when `queues` > 1). The daemon opens
  its queues (`IFF_TAP|IFF_NO_PI|IFF_VNET_HDR`, plus `IFF_MULTI_QUEUE`) and
  passes the descriptors to the VMM with `SCM_RIGHTS`. It never passes the
  name, so a migration target passes its own tap's descriptors. Opening a
  tap that does not exist creates one that lives as long as the VM. With an
  `mtu`, the VMM sets the tap's MTU, which needs `CAP_NET_ADMIN`.
- **An interface's `mac` and `mtu` are optional.** Without a `mac` the VMM
  picks a random one for the device; GetMachine reports the interface as it
  was given, without it.
- **vhost-user-net** sockets are opened by the VMM, as root, through the
  link.
- **`block_path` volumes** are what provider-ceph's krbd VolumePlugin stages:
  the `/dev/rbdN` of the image, mapped on this host. A block device is
  opened `O_DIRECT`. cloud-hypervisor flushes no raw disk before a
  migration's switchover, so a write cached in the source's page cache
  would reach Ceph after the target resumed, or never. These volumes
  live-migrate.
- **`durable_writes`** (GetMachine) says that a write the guest was told is
  done is at the volume's backend, though the guest never flushed it. It is
  true when every writable volume is a block device that the VMM opened
  `O_DIRECT`, on the pinned cloud-hypervisor. It is recorded when the VMM
  opens a disk (boot, hot-plug, a target's Promote), not derived from the
  spec later, and still reported once the VMM is gone. It is false for a
  file-backed volume, an `EmptyDisk`, vhost-user-blk, a path the daemon can
  find neither in `/dev` nor in the host's sysfs (it knows `/dev/<kernel
  name>` and `/dev/mapper/<name>` there), any other cloud-hypervisor
  version, a target before its Promote, and a VM that an earlier version of
  the daemon started. `make test-vm-durable-writes` tests what it promises.
- **The daemon need not see the device.** The VMM runs as a host unit, and
  the daemon may run where the host's `/dev` is not mounted (the chart's
  pod). A `block_path` the daemon cannot see is opened `O_DIRECT` as a
  block device; if it is not one, the VMM's open fails. Only a path the
  daemon sees to be something else (a file-backed volume, which must be
  under `--vm-writable-paths`) is opened through the page cache.
- **vhost-user-blk volumes** work for create, hot-plug, power and offline
  migration. **They do not live-migrate**: PrepareMigration and Migrate
  answer `UNSUPPORTED` ("vhost-user-blk live migration unsupported").
  libvhost-user answers `GET_VRING_BASE` without completing in-flight
  requests, so a request in flight at the switchover is lost and the
  guest's I/O hangs (`make spike`). Core's `Auto` mode reaches Offline for
  such a machine after its prepare timeout (5 min).
- **`EmptyDisk` is ephemeral and offline-only.** It is created on first use
  in `--scratch-dir`, allocated in full, and deleted with the machine (or
  its detach). See *Scratch disks*. Offline migration and
  recovery give a fresh one. Core never live-migrates a machine with one
  (`lifecycle.LiveRefusal`), and the daemon refuses it too (`UNSUPPORTED`,
  "machine has an EmptyDisk").
- **Refused** with `UNSUPPORTED`: VF, vDPA and macvtap interfaces, native
  volume connections (`connection`) and encryption at rest. Only a new
  machine's devices are checked: a repeated CreateMachine, which the
  computelet sends every resync, ignores its interfaces and volumes (ERI
  §7.6). After a live migration SUCCEEDED the source's computelet no longer
  stages its volumes and sends their native connections; they pass.

### Scratch disks

An `EmptyDisk` is a file in `<scratch-dir>/<id>/`, linked from the VM's
directory. The daemon allocates all of its blocks when it creates it
(`fallocate`), so a guest never finds the host's disk full halfway
through a write:
- A disk that does not fit is refused with `RESOURCE_EXHAUSTED` and the
  ERI reason `INSUFFICIENT_CAPACITY`, and no disk or link is left behind:
  - **CreateMachine** checks a new machine's `EmptyDisk`s, all together,
    against the scratch filesystem's free space before it acquires or
    writes anything: no record, no directory, no unit, no holder. The
    computelet, finding no machine, rejects the copy, and the host scheduler
    places it on another host.
  - **AttachVolume** leaves no disk and no link, and the machine keeps
    its volumes. Retrying is the caller's to decide. Core's computelet never
    calls AttachVolume: it sends a machine's volumes with CreateMachine
    only, so this answer reaches only other ERI clients.
  - A **repeated CreateMachine** of a machine the host has answers
    `INSUFFICIENT_CAPACITY` too when its disk does not fit (a Create that
    a crash interrupted before the allocation, or one of two Creates that
    both passed the check). The record and the holder stay. The computelet
    asks GetMachine before it rejects a copy; finding the machine, it
    reports `Ready=False/InsufficientCapacity` on the instance and
    retries after its resync interval.
- Memory is not checked: the guest's memory is a shared mapping the
  kernel fills as the guest touches it, and the unit's `MemoryMax` is a
  limit, not a reservation.
- A scratch filesystem without `fallocate` (`EOPNOTSUPP`) is
  `FAILED_PRECONDITION`.

**Capacity.** The scratch filesystem needs the sum of the `EmptyDisk`
sizes of every machine on the host, plus those of the machines being
created. Scratch disks are not thin: a disk of 100 GiB takes 100 GiB at
once. Give `--scratch-dir` a filesystem of its own, so scratch disks
cannot fill the filesystem of `--state-dir` (`node.json`, the records, the
config disks, the event monitors), which the daemon needs to write. The
state directory itself needs a few MiB per machine.

The default `--scratch-dir`, `<state-dir>/scratch`, does share it. When
the two directories have the same device id (`stat`), the daemon logs a
warning at startup ("the scratch directory shares a filesystem with the
state directory"), and `EmptyDisk`s leave `--scratch-reserve` bytes free:
by default the larger of 64 MiB and 1 % of the filesystem; a negative
value keeps none. A disk that would reach into the reserve is
`INSUFFICIENT_CAPACITY`, in CreateMachine's check as well as at
allocation (a Create resumed, AttachVolume, PrepareMigration). It
bounds what scratch disks take, not what other writers put on that
filesystem. A scratch directory on a filesystem of its own keeps no
reserve: its disks may fill it. There too a disk larger than the free space is
refused before anything is allocated: ext4 would first give it all the space
that is left, and the other machines' disks would fail meanwhile.

A machine created by an earlier version keeps its `EmptyDisk` as a sparse
file in its own directory.

## Hot-plug and detach

Attach is ACPI PCI hot-plug (`vm.add-disk`, `vm.add-net`). The guest must
handle it; Linux does. On a stopped machine the device is there at the next
boot.

**Detach answers `UNAVAILABLE` until the guest ejects the device.** On a
running machine, `vm.remove-device` only asks the guest. The device stays
in the VM, and in GetMachine, until the guest has ejected it, which takes
about a second for Linux. Until then every Detach asks again and answers
`UNAVAILABLE` ("… is being removed; the guest has not ejected it yet;
retry"). An Attach of that name in the meantime is `UNAVAILABLE` too.

The ERI contract allows this (ERI spec §7.6). Callers retry, and must not
unstage a volume, or release what backs an interface, before Detach
answered OK; the computelet does exactly that. A guest that never ejects
(firmware only, no OS) keeps the device, and Detach keeps answering
`UNAVAILABLE`. A Detach of a stopped machine succeeds at once. The boot
volume cannot be detached (`FAILED_PRECONDITION`).

**A device keeps the `attachment_id` it was attached with**, and GetMachine
reports it. A Detach naming an `attachment_id` releases only the device of
that attachment: a device of the name with another `attachment_id` (or
none) is `CONFLICT`, and stays. An Attach of the name with another
`attachment_id` is `CONFLICT` too, even with the same MAC address. That
holds after a crash in the middle of an AttachInterface: the record names
the `attachment_id` before the VMM gets the device, so a repeated Attach
finishes only its own. The provider lists no operation in
`eri.ectobase.dev/safe-retry`, and ignores UpdatePower's `generation`.

**During a live migration the devices are fixed.** From Migrate until the
attempt's outcome is recorded (SUCCEEDED, FAILED or CANCELLED), for the
whole asynchronous send and not only the Migrate call, an Attach or Detach
that would change the VMM's devices answers `FAILED_PRECONDITION` without
an ERI reason (`… is migrating (attempt …): … waits until the migration
ended; retry`), which the computelet retries. A repeated Attach of a
device already attached, or a Detach of a device the machine does not
have, answers as before. GetMachine, CancelMigration and a repeated
Migrate of the attempt still answer. The reverse holds too: while a Detach
is pending (the guest has not ejected the device yet), Migrate of a new
attempt answers `FAILED_PRECONDITION`, because the guest could complete
the eject during the send. The provider has no CPU or memory hot-plug
(it never calls `vm.resize`). What it cannot hold back is a guest that
ejects a device on its own initiative; see *Known issue: the device_tree
deadlock*.

## Restart behaviour

VMs and relay units survive a stop, restart or upgrade of the daemon. A
restarted daemon:
- reads the records and re-adopts the units by name;
- kills the units with its prefix, in its slice, that it has no record of
  (relay units and a leftover freezer check included), but only those
  stamped with its own state directory (see *The state directory*); it
  logs and leaves the others;
- reports a machine whose VMM is gone as `TERMINATED`, and logs its exit
  status (see *A machine whose VMM is gone*);
- starts again the stop of a machine whose desired power is off;
- watches a source migration that was running again, and reads its outcome
  from the markers and the VMM's events (see *Outcomes*);
- goes on taking a guest out of its standstill (see *A guest that stands
  still*);
- routes a target's token again only while it is unclaimed and unexpired,
  and its relay unit runs. A claimed token is never routed again, so it
  stays single-use across restarts.

A restart changes the `instance_id` that Identity's GetInfo and Probe
report: it names one process of the daemon, is random at every start, and is
never stored. Nothing else changes with it. Every VM runs on with its
interfaces and volumes, each still of the `attachment_id` it was attached
with, and repeated calls are answered as before.

A restart never cuts a migration's stream: the stream runs between the two
relay units, not through the daemon.

### Upgrading from a version without `firmware.fd`

A VM created by a version before the firmware link keeps the absolute
firmware path in its VM config: cloud-hypervisor reads that path at every
reboot, and the `firmware.fd` link that the restarted daemon writes into
its directory does not change it. Such a VM reboots fine only while the
old path exists; once it is gone (a store path collected, a package
removed), a guest reboot fails and leaves the VM gone. To refresh
it, recreate the machine, or migrate it offline:
the new VM boots `firmware.fd`. A live migration does not help, as it
carries the VM config, the old path included. Keep the old firmware
until then.

At startup the daemon asks each running VMM for its config (`vm.info`, in
the background) and logs a warning per affected machine ("the machine's
VM boots its firmware from an absolute path"), with the path and whether
it still `exists`.

### A machine whose VMM is gone

A machine whose VMM ended stays `TERMINATED`, whatever ended it: a crash,
a kill, the OOM killer, or a host reboot, however quick. The provider
never starts its VM again, not at startup and not on request:
- `UpdatePower(POWER_ON)` answers `FAILED_PRECONDITION` ("machine <id> is
  TERMINATED: its VMM ended (…), and the provider never starts a VM again;
  delete it and create it anew"). The computelet no longer asks for it: it
  skips the power correction of a `TERMINATED` machine.
- `POWER_OFF` and a repeated `CreateMachine` succeed and change nothing.
- `DeleteMachine` removes it; a new holder (a new id, at a new epoch) gets
  a new VM.

A source that migrated away is `TERMINATED` as well, and `POWER_ON` is
`FAILED_PRECONDITION` for it too.

**Core.** Core recovers a `TERMINATED` machine by itself.
The computelet reports a machine that stays `TERMINATED` past its grace
(`--terminated-grace`, default 30 s), outside a migration, as a recovery
request. The host is alive, so nothing is cut off. Core releases the epoch:
the computelet deletes its machine and lets go of what it had, and the
Machine goes on at the next epoch with a new VM (maybe on the same host),
with a backoff for a VM that keeps crashing.

### A power off while the storage does not answer

After `--graceful-stop-timeout` a power off is a **hard stop**, for a guest
that runs and for one that stands still (below): `vm.shutdown`, and after
45 s without an answer a kill of the VMM's unit. cloud-hypervisor waits in
`vm.shutdown` for the requests its disks have outstanding, so on dead
storage it is always the kill.

- The hard stop is recorded before it begins, and nothing takes it back: a
  POWER_ON answers `FAILED_PRECONDITION` until it is over, also after a
  restart of the daemon. What the guest had only in its page cache is lost,
  as at a power cut.
- It waits for the end of a live migration that runs: until then nobody
  knows whose the guest is.
- cloud-hypervisor answers nothing while a `vm.pause` runs, which takes up to
  30 s per disk. One under way (only in a guest that stands still) delays
  the hard stop by that much.
- **A killed VMM has not always ended.** A discard is an `ioctl`, and a
  thread in it does not end before the storage answers, whatever the signal.
  Until no thread of the VMM's unit is left the machine is `PENDING`, and
  DeleteMachine answers `UNAVAILABLE` ("the unit has threads left in the
  kernel"). systemd gives such a process up after a while and calls the unit
  `failed`; the daemon goes by the unit's `TasksCurrent`. It ends once the
  storage answers, with an error too: a Ceph client that was blocklisted and
  reaches Ceph.
- **A request can outlive even that.** Reads and writes go through io_uring,
  and the kernel keeps those it has when the VMM is gone. The machine is
  `TERMINATED` then, or deleted, and its volume is not free yet: that is the
  volume plugin's to say, and the kernel refuses to unmap a krbd device with
  such a request (`Device or resource busy`). The daemon boots no VM on, and
  hot-plugs no disk of, a block device that has requests outstanding:
  CreateMachine, POWER_ON and AttachVolume answer `UNAVAILABLE` and name the
  disk, and the machine is `PENDING`. The ninth number of
  `/sys/class/block/<dev>/stat` is their count.
- **The kernel counts no request that comes while the device's
  `queue/iostats` is 0.** The daemon then refuses in the same way and names
  the setting, which has to be 1, the kernel's default. **Set it to 1 only once
  the storage answers again** (next item). A device-mapper device takes the 1
  at once, without counting what is outstanding. The daemon therefore
  asks the devices below a device too, as long as nothing else uses them. The
  Ceph volume plugin's device-mapper device is alone on its krbd device, so it
  is fully covered.
- **Do not write a krbd device's queue settings while the storage is away.**
  The write waits until every outstanding request is answered, and until then
  nobody can read the settings either. The daemon reads `queue/iostats` only
  when no request is counted, waits 1 s, and refuses as above, but the one
  thread that reads stays in the kernel, and the daemon's process cannot end
  before the storage answers:
  - *systemd unit*: a stop lasts until systemd gives the process up. The daemon
    let go of its state directory and ports at the SIGTERM, so it can be started
    again then.
  - *chart*: the old pod stays `Terminating`, and a rollout starts no new one for
    that host until it is gone. The host has no MachineRuntime until then. The
    other hosts' Deployments go on.
  - *a daemon that was killed, or crashed*: its state directory and ports stay
    taken, and no new one starts until then.

  The VMs run on in each case, as they are units of their own.
- **Not covered: a device-mapper device on a disk that others use too**, such
  as a volume group's. Such a disk always has some request, so it is left out,
  and the device's own count is all there is. Requests that came while the
  device's `queue/iostats` was 0 are not seen once it is 1 again: leave it at 1,
  or set it back only when no killed VMM's request can be outstanding.

What to do: bring the storage back. If the host has lost it for good, the
machine moves on by a Fence, not by this host.

### A boot while the storage does not answer

cloud-hypervisor opens the disks in `vm.boot`, and hangs there on dead
storage. The machine is `PENDING`, CreateMachine and POWER_ON answer
`UNAVAILABLE`, and the machine starts by itself once the storage is back, in
the same VMM, whether anybody asks again or not. (With Ceph that was up to
80 s after a dead link came back.) A POWER_OFF or a DeleteMachine meanwhile ends
as above: not before no thread of the VMM is left.

The daemon records a `vm.boot` before it sends it, and reads its outcome from
that record and the VMM's `events.json`, also after a restart:

- `booted`: the guest ran. If it powered itself off since, it is not started
  again by a repeated CreateMachine.
- every event, and no `booted`: the guest never executed an instruction. What
  the failed `vm.boot` left is cleared (`vm.shutdown`), and the next
  CreateMachine or POWER_ON boots it again, in the same VMM and epoch.
- anything else, such as a file that is missing or ends in half a record: the
  VMM is killed and the machine is `TERMINATED`.

Keep space free where `--state-dir` is. cloud-hypervisor ignores a failed write
of an event: on a full disk the whole `booted` can be missing while later events
are written. If the `vm.boot` outlived its call or the daemon, that reads as
"never ran", and a guest that ran and powered itself off is booted again.

## Live migration

**Live migration is experimental and off by default**
(`--disable-live-migration`, default true). Core live-migrates only between
MachineRuntimes that advertise `eri.ectobase.dev/live-migration`,
`eri.ectobase.dev/migration-durable-cancellation` and
`eri.ectobase.dev/migration-paused-receive`. With
`--disable-live-migration=false`, a working cgroup freezer and the pinned
VMM, **cloud-hypervisor v55.0.0** (its `--version` line), this provider
advertises all three: it receives a migration paused, and only a validated
`Promote` resumes the guest (*Paused receive and Promote*, below). A host
running any other cloud-hypervisor version advertises live migration
`"false"`, answers `PrepareMigration` and `Migrate` `UNSUPPORTED`, and
keeps offline migration: the relays' paused receive speaks the pinned
version's migration protocol, and nothing else is tested. Keep
`--live-migration-min-uptime` at its default (10 s): it mitigates the
device_tree deadlock (*Known issue*, below), which paused receive does not
change.

### The relay units and the router port

A migration's two halves each run in a relay unit
(`<prefix><id>:relay.service`):

1. **Target, PrepareMigration** of an attempt (`attempt_id`, required).
   The daemon starts the target VMM receiving on `migrate.sock` and checks
   that it is the pinned version. It binds the receive to the attempt
   (`receive-attempt`), mints a one-time token, starts the target relay
   unit listening on `handoff.sock`, and registers the token's SHA-256 with
   its router. The endpoint is `ch-migrate://<--migration-advertise>/<token>`.
2. **Source, Migrate.** The daemon starts the source relay unit listening
   on `relay.sock` and calls the VMM's `vm.send-migration` to it. The relay
   first accepts the VMM, then dials the target.
3. **The router** is the daemon's listener on `--migration-listen`. The
   source sends one line in the clear, `ECTOBASE-CH-MIGRATE/3 <sha256 of
   the token>`. The router looks up the hash and passes the TCP
   connection's descriptor to that machine's target relay; it keeps nothing.
   It is the only port a host needs, and it must be reachable from the
   other hosts of the migration group. The VMMs themselves listen only on
   unix sockets.
4. **The target relay** serves TLS 1.3 on the handed-over connection,
   checks the token and the attempt inside it, records the claim
   (`relay-claimed`), and carries the stream to `migrate.sock`, reading
   and validating cloud-hypervisor's framing: the VMM receives the guest
   paused (*Paused receive and Promote*).

### mTLS and the CAs

Every host has a certificate of its own cell's CA for both TLS server and
client use, of the organization `ectobase:migration`, valid for the host of its
`--migration-advertise` (an IP or DNS SAN), and trusts the CAs of all cells. The
source's relay verifies the target's certificate against the endpoint's host.
The target's relay requires a client certificate. Both refuse a certificate that
is not of `ectobase:migration`: a cell's CA also issues those of the cell's other
clients. TLS 1.2 and older are refused.
cloud-hypervisor 55 has its own migration TLS; the relay is kept anyway for
the one-time tokens, the single port, and the switchover markers.

### One-time tokens

A token admits one source for one machine, once, within
`--migration-token-ttl` (10 min by default):
- only its hash travels in the clear, and it admits nobody without a
  host's migration certificate and the token itself;
- the token goes only inside TLS, as `TOKEN <token> <machine id>
  <attempt>`, and is compared in constant time;
- a wrong token is refused and spends nothing, and so is a source of
  another attempt than the one the receive is bound to; an expired token,
  or one for another machine, burns it (the relay ends);
- a claim is recorded durably, so it is never admitted twice, not even
  across a restart.

**Where the token is.** The endpoint carries the token
(`ch-migrate://<host:port>/<token>`), and the endpoint is not secret to
the control plane: it is in the target's PrepareMigration answer, the
source's Migrate request, the source's `GetMachine` (the migration's
`target_endpoint`), and core's MachineInstance and Machine status. Whoever
reads those within the token's lifetime can claim it, but only with a
host's migration certificate: that, not the token, keeps other parties
out. Keep `--migration-token-ttl` short, and the hosts' keys on the hosts.

A repeated PrepareMigration of the attempt returns the same endpoint while
the receive is waiting, under way or received. One of another attempt
binds a waiting receive (unclaimed) to it anew, at the same endpoint, and
is `CONFLICT` once a source claimed the receive or the guest arrived. It
replaces a receiver only once its VMM is gone, its receive failed, its
token expired unclaimed, or its relay is gone, and never one that received
the guest.

### The switchover: markers and the freeze

The source relay reads cloud-hypervisor's migration framing. Anything it
cannot follow before `Complete` (MemoryFd, PageFault, an unknown command)
ends both sides. That is safe, because the target holds the guest only
after the completion. At `Complete` it does this, in order:

1. **Freeze** the source VMM's unit (systemd `FreezeUnit`, within 10 s).
   If that fails, it thaws the VMM and sends nothing more; the source runs
   on and the migration is FAILED.
2. Record **`complete-forwarded`** (written durably), then forward
   `Complete`. From here on the target may hold the guest (paused).
3. On the target's OK, record **`complete-acked`**, and write the OK into
   the frozen VMM's connection.
4. Record **`complete-delivered`**, and thaw the VMM. It reads the OK,
   finishes and exits.

An Error answer to `Complete` is not passed on: the target may hold the
guest in part.

**The freeze past Complete** is what keeps a single guest. cloud-hypervisor
resumes the source when its connection breaks after `Complete` (see
*Known gaps* in the README). Holding the connection open is not enough,
because a relay that dies (a kill, OOM, a crash) closes it. Frozen, the
VMM cannot resume, whatever happens to the relay. Also:
- A source relay ignores SIGTERM, SIGINT and SIGHUP, and its unit has
  `OOMScoreAdjust=-1000`.
- Once `Complete` has been forwarded, it never closes the VMM's side on its
  own.
- Once the target relay forwarded the completion, it reads the target
  VMM's answer whatever becomes of the source: cloud-hypervisor writes its
  OK after restoring the guest, and shuts the received VM down if that
  write fails.

The daemon thaws a frozen VMM in two cases:
- on `complete-delivered` (a relay that died before its thaw);
- when the relay ended without `complete-forwarded` (Complete never left).

If it finds the VMM thawed past `complete-forwarded` without
`complete-acked`, it freezes it again. A VMM frozen past an unanswered
`Complete` stays frozen until DeleteMachine, which kills it and only then
thaws its unit. Never thaw it by hand.

**A VMM that ends while it is thawed.** The source VMM ends as soon as it has read
the OK, often before systemd (seen with 262) heard that its unit is thawed. systemd
then removes the empty cgroup, never answers the thaw, and shows the unit as
`thawing` for good, with `SubState=exited`: it refuses to stop it ("Cannot stop
frozen unit") and to thaw it again. The daemon and the relay know this state. They
take it for an ended VMM only if systemd says that the unit has no main process and
no cgroup any more. DeleteMachine then freezes and thaws the unit once more, which
without a cgroup only sets its state, and stops it as any other. A unit that may still
have a process is not touched, and DeleteMachine is `UNAVAILABLE` until it is gone.

### Paused receive and Promote

The received guest executes nothing on the target until a validated
`Promote` (design §4.22.2). cloud-hypervisor needs no patch for it: its
`CompletePaused` (command 8) finalizes a receive without resuming the
guest, and the target relay sends it in place of the source's `Complete`
(5).

**The target relay** parses and validates every request before it reaches
the VMM, and fails closed: the stream must open with a `Start` carrying
the pinned VMM's migration protocol version (0), carry only `Config`,
`Memory` and `State` with empty command headers, and end in a `Complete`
without a payload after `State` (a `CompletePaused` from the source is
forwarded as it is). Anything else (an unknown or malformed completion,
another protocol version, MemoryFd, PageFault) aborts the receive: both
connections close, the VMM gets no completion, and a `Complete` is never
forwarded in its place. A source that already forwarded its `Complete`
then hears no OK: its VMM stays frozen and the migration RUNNING
(*A migration stuck RUNNING after Complete*). Once the VMM answers OK to
the paused completion, the relay records **`received-paused`** (with the
attempt) in the target's directory, and only then passes the OK on: the
source never reports SUCCEEDED for a receive the target did not record.

**The receive states** (`GetMachine`'s `receive`, from the record, the
relay's markers and the VMM):

| Receive | Machine state | Meaning |
|---|---|---|
| `PREPARING` | `AWAITING_MIGRATION` | PrepareMigration bound the receive to its attempt |
| `RECEIVING` | `AWAITING_MIGRATION` | a source claimed it; the transfer runs |
| `RECEIVED_PAUSED` | `PAUSED` | the VMM holds the guest, paused (`received-paused`, or its `migration-receive-finished`, which under the relay never means running) |
| `PROMOTING` | `PAUSED`, or `RUNNING` once resumed | a Promote recorded its intent before the resume |
| `PROMOTED` | `RUNNING`, mode `ACTIVE` | the guest runs here |
| `LOST` | `TERMINATED` | the VMM ended (or holds no VM) before the promotion: the received guest is gone |

**Nothing but Promote resumes it.** `GetMachine`, `ListMachines`, a
restart of the daemon (which reads its records and observes only) and
`DeleteMachine` (which discards it) never call `vm.resume`. `UpdatePower`,
either value, of a `RECEIVED_PAUSED` or `PROMOTING` target is
`FAILED_PRECONDITION` with reason `PROMOTION_REQUIRED`.

**Promote** names the attempt (`attempt_id`, required) and the target's
machine_id and epoch; another attempt, machine_id or epoch is `CONFLICT`.
It is a durable state machine, so a repeated or ambiguous Promote is safe:

1. `RECEIVED_PAUSED` is recorded `PROMOTING` before the resume;
2. with the VM `Paused`, it calls `vm.resume` (the one authorized resume);
   with the VM `Running`, an earlier Promote resumed it and its answer was
   lost: it confirms without a second resume. cloud-hypervisor refuses a
   second `vm.resume` (`InvalidStateTransition`), so Promote decides from
   its record and the VM's state, never from that error;
3. the machine turns `ACTIVE`, the receive `PROMOTED`, and the promotion's
   evidence (machine_id, epoch, attempt) goes to
   `<state-dir>/promotions.json`.

A repeat of a `PROMOTED` machine answers OK without a resume while its VMM
holds the VM. A target whose VMM ended or holds no VM is recorded `LOST`
and answers `EXECUTION_STATE_LOST`, never OK; a VMM that does not answer,
or is frozen, is `UNAVAILABLE`, which the computelet repeats. A machine
without a record (deleted) is OK only with the evidence that this
machine_id, epoch and attempt reached `PROMOTED`, and
`EXECUTION_STATE_LOST` otherwise. A newer epoch's promotion of the same
Machine retires an older epoch's evidence.

**The VMM's death loses the guest.** Once the source exited, the only copy
of the guest's memory and CPU state is in the target VMM: a target VMM
that dies, before or after core's commit, is `LOST`, and core recovers
the Machine from its volumes (design §4.22.2, *Live migration and a later
destination failure*).

`make test-vm-paused-receive` checks it across two NixOS VM hosts
(`test/pausedreceive`): a guest of four vCPUs, each running a counter,
migrates over TLS between the relays with the min-uptime mitigation on and
no shared writable disk; until Promote no vCPU thread of the target VMM
runs and no counter advances, also across a restart of the target's
daemon; after it every counter goes on.

### Outcomes

The source's migration phase comes from positive evidence only. The VMM's
exit status is never evidence, and neither is `vm.info` during a send:
cloud-hypervisor answers it from a copy taken when the send started.

| Evidence | Phase |
|---|---|
| `complete-acked`, or the VMM's `migration-finished` event | SUCCEEDED |
| `complete-forwarded` without `complete-acked` | RUNNING; once the relay is stranded or gone, or after a minute without an answer, with a message that says what to do; if the VMM is gone too, core recovers the VM by itself |
| no `complete-forwarded`, relay unit running | RUNNING (Complete may still come) |
| no `complete-forwarded`, relay ended, VMM gone | FAILED ("Complete never reached the target") |
| no `complete-forwarded`, relay ended, VMM still sending | RUNNING |
| no `complete-forwarded`, relay ended, VM `Running`, its events show the vCPUs running | FAILED, or CANCELLED after a CancelMigration |
| the same, but its events show that the send's pause failed (`pausing`, then the send's end) | FAILED, or CANCELLED after a CancelMigration, and the machine `PAUSED` (*A guest that stands still*) |
| the same, but its events do not say | RUNNING, after a few seconds with the operator's message; nothing is done to the VM |
| no `complete-forwarded`, relay ended, VM `Paused` | RUNNING (cloud-hypervisor resumes after a failed send) |
| no `complete-forwarded`, relay ended, VM `Created` or none, after `migration-starting`, unless its events show it shut down after the send had failed (then FAILED) | RUNNING (never FAILED: the VM may have been handed over), and core recovers the VM by itself |
| VM `Created` or none, with no `migration-starting` since the send | FAILED (the guest powered off first) |

FAILED and CANCELLED say that nothing was handed over and never will be
(`transfer_started` is false), not that the guest runs: the machine's state
says that.

**CancelMigration** asks the VMM (`vm.cancel-migration`) and never cuts the
relay. Before the switchover the source reports CANCELLED and runs on.
Past it, the VMM completes, and the source reports SUCCEEDED; core then
rolls forward. **Promote** on the target needs the received guest
(`RECEIVED_PAUSED`); until then it is `FAILED_PRECONDITION`, which core
retries.

**Migrate of a machine that does not run** (powered off, no VM, or its
VMM ended) is `UNSUPPORTED`: it can move offline only. The computelet takes
that as the attempt's definitive answer and reports the migration Failed.
A machine still being created, or a paused guest, is a plain
`FAILED_PRECONDITION`, which it retries.

### A guest that stands still

For the switchover cloud-hypervisor stops the vCPUs, then waits up to 30 s
per disk for the requests the disk has outstanding. If the disk's storage
does not answer in that time, the send fails, before `Complete`. But
cloud-hypervisor (55, and its main branch in December 2026) then leaves the
vCPUs stopped, also when the storage is back: the VM still counts as
`Running`, and only a `Paused` one is resumed.

The daemon reports this as it is and repairs it:
- The migration is FAILED (or CANCELLED) at once. Its message says since
  when the guest stands still, and why. The machine is `PAUSED`, power on.
- The daemon calls `vm.pause` until one succeeds, which it does once the
  storage has answered every request (with an error too: a Ceph client that
  was blocklisted), then `vm.resume`. It tries without a limit, with 1 to
  30 s in between. Then the machine is `RUNNING`, and the message says since
  when. The guest noticed a pause; its requests are answered, none is lost.
- Until then a Migrate, an Attach and a Detach answer
  `FAILED_PRECONDITION`, and are to be repeated.
- **POWER_OFF** ends it. If the storage comes back within
  `--graceful-stop-timeout`, the guest goes on, gets the power button and
  shuts down cleanly. After it comes the hard stop (*A power off while the
  storage does not answer*), which a `vm.pause` under way may delay by up to
  30 s per disk. The guest is not resumed any more then. **DeleteMachine**
  kills the VMM at once.
- A restart of the daemon changes nothing of this: the record names the
  standstill before the first `vm.pause`, and `events.json` says how far it
  got. The daemon pauses a VM only while the record, the relay's markers,
  the events and the VMM agree that it stands still.

What to do: bring the storage back, or power the machine off.
`events.json` shows `pausing` and then `migration-failed`, without a
`resumed` after it.

### A migration stuck RUNNING after Complete

The source's MachineInstance shows `status.migration` with phase Running
and one of these messages:
- "Complete was forwarded to the target and its answer never came back:
  the target may hold the guest, paused; the source VMM is frozen; resolve
  it: if the target has migration-receive-finished and its VMM still
  runs, roll it forward (ectobase-ch-machineruntime roll-forward);
  otherwise (also when the target VMM died after the receive) kill the
  target VMM, then resolve it with compute.ectobase.dev/recover";
- "… the source VMM is gone (…): core recovers the VM from its volumes by
  itself, unless it is rolled forward before …";
- "… and the source resumed the guest: both hosts may have run it; the
  source VMM is frozen now; …".

**If the source VMM is gone, there is nothing you have to do.** The source's host
sees that its machine ended and asks core for the recovery, 30 seconds later: the
VM starts again from its volumes, at a new epoch, and the target is given up. Only if
you want to keep the guest's memory, roll forward (below) before that. The same goes
for a source whose VMM has no VM any more, or one that is `Created`, though Complete
never reached the target: only its recovery is left.

As long as the source VMM is there, frozen, core keeps waiting: the source's word is
definitive, and neither time nor silence is an answer. The guest's memory may now
be on the target alone,
paused: the target never resumes it without a Promote, and core promotes
only after the source's SUCCEEDED.

**What to check**, with `<id>` the machine's instance id:

1. On the source host, in `<state-dir>/vm/<id>/`:
   - `complete-forwarded` exists and `complete-acked` does not. With
     `complete-acked`, the migration is SUCCEEDED and not stuck.
   - `relay-status`: the relay's last word, if it wrote one.
   - `events.json`: the last `paused`/`resumed` event says whether the
     source guest ran after the send.
2. On the source host, the units:
   - `systemctl show -p ActiveState,FreezerState ectobase-vm-<id>.service`:
     the VMM should be `active` and `frozen`.
   - `systemctl status 'ectobase-vm-<id>:relay.service'`: running
     (stranded: no answer came back) or gone (killed, OOM, crashed).
3. On the target host, in the target machine's directory:
   - `received-paused` and `events.json`'s `migration-receive-finished`
     mean the target holds the guest, paused (`GetMachine` shows it
     `PAUSED`, `RECEIVED_PAUSED`). `migration-receive-failed` means its
     receive failed; the guest never ran there.
   - `relay-claimed`: the source's stream did reach this relay.
   - `systemctl status ectobase-vm-<target id>.service`: the target VMM
     must still be `active` for a roll forward. One that ended after
     `migration-receive-finished` (Complete delivered, its answer lost,
     then the VMM died) took the guest's memory with it.
4. Make sure the network between the hosts is not just slow. While the
   relay still runs, unstranded, an answer may yet come.

**Do not** thaw the source VMM (`systemctl thaw`) or kill its relay to
"unstick" it. A thawed source VMM whose connection is closed resumes the
guest, and then both hosts run it on the same disks.

There are two resolutions. Which one depends on the target (step 3).

**The target has `migration-receive-finished` and its VMM still runs:
roll forward.** The target holds the guest, paused, with its memory: the
migration did succeed, only its answer was lost. This loses nothing.
Applies when the source VMM is frozen or gone and its guest never resumed
(the first two messages). On the source host, run:

```
ectobase-ch-machineruntime roll-forward --state-dir=<state-dir> <id>
```

It records `complete-acked` in `<state-dir>/vm/<id>/`, as the source relay
would have on the target's OK, and refuses a migration whose Complete was
never forwarded. The daemon (running, or when it starts) then reports the
migration SUCCEEDED, and core rolls forward and promotes the target as
after any migration: its Promote resumes the guest. The source VMM stays
frozen until core's DeleteMachine of the source kills it. Writing
`complete-acked` by hand (any content) does the same. Never roll forward without
`migration-receive-finished` on the target, nor when its VMM is gone: the
marker is no guest, and a roll forward to it promotes nothing (core would
then recover from the lost target, later).

**Otherwise: recover, after the target VMM is dead.** The target has
`migration-receive-failed`, or nothing, or its VMM ended after
`migration-receive-finished` (Complete was delivered and its answer lost,
then the target died: the source stays frozen and a cancel only gets
CANCEL_REQUESTED, so without this the migration never ends), or the source
guest resumed (the third message), or the target host cannot be reached.
Recovery does not stop the target's VMM. Core's recovery fences, with the
source's epoch, every burned epoch above it whose grants are still there, the target's
included, so the storage refuses a target VMM that still runs (core's
terminated-recovery spec, §2). The steps below stay, as defence in depth:
they do not depend on the storage provider's fence, nor on the target's
grants still being listed. So:

1. **Make sure the target VMM is dead first.** On the target host, kill
   its unit:
   `systemctl kill --signal=SIGKILL ectobase-vm-<target id>.service`,
   and check that `systemctl show -p ActiveState ectobase-vm-<target id>.service`
   is no longer `active`. If the target host cannot be reached, fence it
   or power it off (out of band: IPMI, the hypervisor, the switch port)
   before going on.
2. Annotate the Machine in central with `compute.ectobase.dev/recover: "<N>"`,
   where `<N>` is its `status.epoch` there. The epoch in the names of the
   cell's instances may be higher: a cell counts on from it by itself. The
   annotation takes the RBAC verb `recover` on `machines`. Core's recovery then:
   - ends the migration;
   - fences epoch N and every one above it that was given out, so the source's
     and the target's;
   - starts the Machine at a new epoch above all of them.

The guest restarts on a new placement from its volumes; anything only in
memory is lost. If the source guest resumed after the send (the third
message), both hosts may have written to the disks: check the guest's
filesystems after the restart. The source's DeleteMachine kills the frozen
VMM (SIGKILL, then a thaw of its unit, so its processes die without running
any more code of their own), and only then its relay. The target epoch is
released.
See core's recovery spec (the annotation, §3) and migration spec (§3.8).

**Do not stop the hosts while a migration is stranded.** A host shutdown,
a reboot, or `systemctl stop ectobase-vms.slice` kills every VM and relay
unit. On the target, that ends the guest that may be the only copy with
its memory: a roll forward is then no longer possible, only a recovery
from the volumes. On the source it ends the frozen VMM and its relay; the
markers stay, and the migration stays stuck. Resolve the migration first.

### The freezer check

With live migration enabled, the daemon checks the freezer at startup. It
starts a VMM without a VM in a unit of its own,
`<prefix>:freezer-check.service` in its slice, freezes it, checks that
systemd reports it frozen, thaws it, and kills it, all within 30 s. If
that fails, the daemon:
- logs a warning;
- advertises `eri.ectobase.dev/live-migration: "false"`, without a
  migration group;
- answers `UNSUPPORTED` to PrepareMigration and Migrate.

Offline migration still works. The daemon retries the check every 30 s
in the background. Once one succeeds, it logs so, advertises
`live-migration: "true"` with its migration group, and accepts
PrepareMigration and Migrate, without a restart. Fix the host (cgroup v2,
a systemd with `FreezeUnit`).

### The migration group

Identity advertises `eri.ectobase.dev/migration-group`. It is the SHA-256
of:
- the first processor's vendor, family, model, stepping and CPU flags
  (sorted, deduplicated) from `/proc/cpuinfo`;
- the `cloud-hypervisor --version` of the binary `--cloud-hypervisor`
  resolves to;
- the relays' protocol version (`2`, as in `ECTOBASE-CH-MIGRATE/2`): hosts
  whose relays cannot speak to each other never pair;
- the SHA-256 of the firmware `--firmware` resolves to.

Core live-migrates only between hosts of one group. It is strict: any
difference in CPU flags, the cloud-hypervisor version, the relay protocol
or the firmware splits the group. Hosts of different groups still migrate offline.
`eri.ectobase.dev/device-kinds` is `DEVICE_KIND_TAP,DEVICE_KIND_VHOST_USER`.

### Known issue: the device_tree deadlock

**Status: live migration on cloud-hypervisor 55 is not qualified, and is
off by default** (`--disable-live-migration` defaults to true; the chart's
`machineruntime.flags.disable-live-migration` too). Turn it on only in
qualification and reproduction environments. The mitigation below makes
the deadlock rarer. It does not remove it, and it does not qualify live
migration.

**The deadlock.** cloud-hypervisor 55 takes two locks in opposite orders
(upstream: cloud-hypervisor#9463):
- **vCPU.** A guest moves a PCI BAR. The vCPU holds the device's lock and
  waits for the VMM's `device_tree` (`config_space_write` → `move_bar` →
  `update_device_tree`).
- **Migration worker.** The send holds `device_tree` while it locks each
  device. This happens at the migration's start
  (`notify_started_migration`, `start_dirty_log`) and in every dirty-log
  collection (`dirty_log`).

When the two overlap, both threads block for good.

**Symptoms:**
- The guest hangs (its vCPU is blocked).
- The source VMM emits neither `migration-finished` nor
  `migration-failed`, and the attempt stays `RUNNING`.
- `CancelMigration` does not end it: the worker never reaches a
  cancellation point.
- A stack dump of the source VMM (gdb) shows a `vcpu*` thread in
  `AddressManager::move_bar` and the `migration-worker` thread in
  `Mutex<dyn Migratable>::lock`, under `notify_started_migration`,
  `do_memory_migration` or `dirty_log`.

The only recovery is to kill the source VMM. The guest is then lost on
this host. The target never received Complete, so recover the machine as
in *A machine whose VMM is gone*.

**When guests move BARs.** The firmware (OVMF `CLOUDHV.fd`) programs every
virtio device's BAR about 0.22–0.28 s after `vm.boot`:
- 80 of 80 boots on an idle host, firmware alone or booting Linux.
- Under CPU and I/O pressure the program ran up to 3.0 s after boot
  (20 boots, load ≈ 50 on 16 CPUs).
- The Linux test guest moved none afterwards.

Any guest can move a BAR at any later time, for example by writing its
PCI config space. A migration that overlaps such a write deadlocks,
however long the guest has run.

**The mitigation: `--live-migration-min-uptime`** (default `10s`).
Migrate refuses a new attempt while the guest has run less than this since
its latest boot, reboot, restore or arrival by live migration:
- The refusal is `FAILED_PRECONDITION` without an ERI reason, which the
  computelet retries. Its message gives the uptime and the time left
  (`… is not yet eligible for live migration: its guest has run 1.2s
  since its latest boot, less than --live-migration-min-uptime 10s …;
  retry in 8.8s`).
- A repeated Migrate of an attempt that already started is answered as
  before.
- Nothing is ever turned into an offline migration.

**How the uptime is measured.** It comes from the VMM's event monitor:
the timestamp of its latest `booted`, `rebooted`, `restored` or
`migration-receive-finished` event. An event in progress (`booting`,
`rebooting`, `restoring`) counts as uptime 0.

The timestamps are on the VMM's monotonic clock, counted from its start.
The daemon bounds that clock's origin from above, on its own monotonic
clock:
- the VMM answered a ping at time t, so its monitor had started by t;
- an event read at time t was written by t.

The result is a lower bound of the uptime. A wall-clock step does not
move it.

**After a restart.** The bound lives in memory, per VMM process: a new
VMM forgets it. A restarted daemon has lost it. It bounds the origin
again from each VMM's events when it adopts the VMs, so the window
restarts conservatively from the VMM's latest event. A guest that booted
long ago may then be refused for up to the period once after a daemon
restart.

**Measurements** (the workspace's `chlm-repro.sh`; stock cloud-hypervisor
55.0, firmware alone, 1 vCPU, 256 MiB; a local receiver; migration
started at the delay plus 0–100 ms):

| Migration start after the latest boot | Conditions | Attempts | Deadlocks |
|---|---|---|---|
| 170–230 ms (the BAR window) | idle host | 100 + 100 | 10 + 14 |
| 0–100 ms (immediate) | idle host | 100 | 0 |
| 0.5 s, 1 s, 2 s, 5 s, 10 s | idle host | 100 each | 0 each |
| 10 s | CPU and I/O pressure: stress-ng in a capped scope, 4 runs in parallel, a core test suite running too (load 50–60 on 16 CPUs) | 200 | 0 (195 finished; 5 runs passed the 30 s timeout without an outcome event, but the source VMM had exited by the stack dump: not the deadlock signature, cause unknown) |
| 10 s after a `vm.reboot` | idle host | 99 | 0 |
| 10 s, `vm.reboot` 0–300 ms after the send started (an API reboot; CH appears to hold it back while the send owns the VM, so this is not a guest-initiated reset) | idle host | 100 | 0 |
| 10 s, with a guest rewriting a BAR in a loop | idle host | 51 | 51 (all, at the send's start, `notify_started_migration`) |

**Reading the numbers:**
- An immediate migration of a small guest finished before the firmware
  reached its BARs. The hazard is an overlap with the BAR writes, not an
  early start as such. A larger guest's longer send, or a slower host,
  widens the overlap.
- No deadlock at any period ≥ 0.5 s is not proof. 0 of n bounds the
  rate below about 3/n (95 %, one-sided): 3 % for 100 runs, 1.5 % for
  200, and only under the conditions measured.
- The period has to cover the firmware's BAR writes on a loaded host:
  3.0 s was the longest seen, and `10s` leaves a margin over it.
- A guest that moves BARs later is not covered at all (the last row).

**What the mitigation does not cover:**
- BAR moves after the window: a guest that reprograms PCI config space,
  maliciously or otherwise, can hang its own migration and its guest at
  any time.
- A reboot or reset that the guest starts during a send.
- Hosts much slower than measured.

The send-side signature is a migration that stays `RUNNING` without
progress: watch for it. Core's planned migration watchdog is to report it
as stalled.

**Removal plan.** The flag and the default-off are temporary. Once
cloud-hypervisor fixes the lock order upstream (#9463):
1. Pin the first release with the fix.
2. Re-run the qualification (the workspace's
   `docs/records/2026-12-20-ch-patch-qualification.md` lists the
   acceptance table).
3. Default `--disable-live-migration` back to false.
4. Remove `--live-migration-min-uptime` (or default it to 0 for a
   release, then remove it).

A downstream patch (branch `qual/ch-device-tree-lock-order`) is deferred
until it passes the same qualification and has its own removal plan.
