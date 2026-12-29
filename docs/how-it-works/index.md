---
title: "How it works"
description: "Units, directories and devices: what the runtime makes on a host for each VM"
---

# How it works

On each host runs one daemon, `ectobase-ch-machineruntime`. The [computelet](https://ectobase.dev/how-it-works/computelet/)
of the host calls it on a unix socket, through [ERI](https://ectobase.dev/reference/eri/), and never sees Cloud
Hypervisor. The daemon starts the VMs, but none of them is its child:

```mermaid
flowchart LR
  C[computelet] -->|ERI, unix socket| D[ectobase-ch-machineruntime]
  D -->|D-Bus| S[systemd of the host]
  S -->|starts| V1["ectobase-vm-&lt;id&gt;.service<br/>Cloud Hypervisor"]
  S -->|starts| V2["ectobase-vm-&lt;id&gt;.service<br/>Cloud Hypervisor"]
  D -.->|API socket| V1
  D -.->|API socket| V2
```

So the daemon can stop, crash or be updated, and the VMs run on. [Surviving a restart](restart.md) explains what that
takes.

## A unit for each VM { #unit }

A VM is the transient unit `ectobase-vm-<id>.service` in the slice `ectobase-vms.slice`. `<id>` is the instance of the
Machine. The unit has

- `MemoryMax`: the memory of the VM plus `memory-overhead`. The guest's memory is shared, so it counts as `shmem`,
- `CPUQuota` and `CPUWeight`: from the CPUs of the class,
- `KillMode=mixed`, `RemainAfterExit=yes`, and no restart,
- systemd's sandbox, [below](#sandbox).

All of this is fixed when the run begins. After a power off the unit and its Cloud Hypervisor stay, without a guest, and a
power on boots the guest again in the same process.

**A VM that ended is never started again by the daemon**, whatever ended it: a crash, the OOM killer, or a reboot of the
host. It is `TERMINATED`, and a power on is refused. The run may have been given to another host in the meantime, so
only the cell may decide. After 30 seconds the computelet asks for a recovery, and the Machine goes on as a new run.

## A directory for each VM { #directory }

`<state-dir>/vm/<id>/` is the working directory of its Cloud Hypervisor:

| File | What it is |
|---|---|
| `state.json` | the daemon's record of the VM |
| `api.sock`, `serial.sock` | Cloud Hypervisor's API, and the serial console |
| `events.json` | what Cloud Hypervisor reports, such as `booted` or `migration-finished` |
| `config.img` | the [config disk](../use.md#config-disk), 2 MiB |
| `firmware.fd` | a link to the firmware |
| `vol-<name>.blk`, `vol-<name>.sock` | a link to each disk |
| `if-<name>.sock` | a link to each vhost-user interface |
| `relay.json`, `relay-*`, `complete-*`, `received-paused` | only while [a VM moves live](live-migration.md) |

The VM's configuration names all of these without a path. On a live move the target gets the configuration of the source
unchanged, and still finds its own devices in its own directory.

The firmware is read again at each reboot of the guest. A restarted daemon points `firmware.fd` at its own firmware, so
an update that removes the old file breaks no reboot.

## Devices

| Device | How the VM gets it |
|---|---|
| tap | The daemon opens the queues of the tap and hands over the open descriptors, never the name. So the tap may have another name on each host. Cloud Hypervisor sets the MTU, and chooses a random MAC address if the plugin gives none. A tap that is missing is made, and lives as long as the VM |
| vhost-user interface | Cloud Hypervisor opens the plugin's socket |
| block device, such as krbd | virtio-blk, opened with `O_DIRECT`. **A write must not wait in the page cache of the host:** Cloud Hypervisor does not flush it before a live move, and it would arrive after the target has written |
| file | virtio-blk through the page cache. With `O_DIRECT` the guest could see blocks of 4096 bytes, and an image that was partitioned for 512 does not boot from that |
| vhost-user-blk | Cloud Hypervisor opens the plugin's socket. Such a VM cannot move live |

Refused with `UNSUPPORTED`: virtual functions (VF), vDPA and macvtap, volumes that the runtime would have to connect
itself, and encryption at rest.

??? note "Files, and a path that the daemon cannot see"

    The daemon may run in a pod that does not see the host's `/dev`. A path that it cannot see is taken for a block
    device. A file has to be visible to the daemon, or it is opened the wrong way. That is why the chart mounts every
    directory of `vm-writable-paths` into the pod.

### Did the guest find a new device? { #driver-activation }

A running VM can have a device that its guest has yet to find. For a disk on a block path or a network card
on a tap, the pinned Cloud Hypervisor reports `virtio-device.activated` in `events.json` when the guest driver
activates it. The daemon reports that observation to the host under the device's ERI attachment ID. After
30 seconds from a successful live add without that event, it can report that it has seen no activation yet.
An event can be lost. Even a disk in use can give this hint.

The daemon records the position in the event file **before** asking for the add. The guest may be faster than
the answer. It keeps that position and the time of the first confirmation in `state.json`, so a repeated call or
a daemon restart does not start the wait again. When a name is reused it needs the old device's removal in the
log before the new add. Otherwise a late event might name the wrong disk or card.

A boot or a promotion establishes the starting position. A VM adopted from an older daemon has no such
position and produces no observations until its next boot or promotion. A new boot must reach the monitor
before the daemon watches a new add. The daemon keeps the last complete read in memory and saves a checkpoint
with each plug or removal. After a restart it checks against the last saved position. It cannot detect the loss
of events that never reached that checkpoint.

The daemon leaves out boot devices, devices that came with a live move, vhost-user devices and observations
during a handover. It can also leave out an observation when the history is uncertain, for example if the
log is incomplete, has been replaced or exceeds 1 MiB. A fresh boot starts a fresh history. The daemon never
uses these hints to decide which devices to add or remove, when to move a VM or when to stop it.

### Writes that are done { #durable-writes }

For each VM the daemon reports `durable_writes`: whether a write that the guest was told is done is at the storage, even
if the guest never flushed it. ectobase needs this to know whether a cut-off host can have cost writes. It is true if
all writable disks are block devices opened with `O_DIRECT`, on the tested version of Cloud Hypervisor. It is noted when
the disks are opened, and not worked out later. For files, for vhost-user-blk, for a device that the daemon cannot
identify in `/dev` or the host's `/sys`, for a VM that an earlier version of the daemon started, and for a target before
its `Promote` it is false.

### Taking a device away { #detach }

Cloud Hypervisor asks the guest to let go. Until the guest did, the detach answers `UNAVAILABLE`, and the caller must
not take the disk from the host. The computelet repeats the call. A device keeps the `attachment_id` that it came with:
a call with another one is a `CONFLICT` and changes nothing.

## The sandbox { #sandbox }

The units of the VMs and of the relays run with `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`,
`ProtectKernelTunables`, `ProtectKernelModules`, `ProtectControlGroups`, `RestrictSUIDSGID`, `LockPersonality` and
`RestrictRealtime`. A VM can write to the state directory and to `vm-writable-paths` only. With `DevicePolicy=closed` it
opens `/dev/kvm`, `/dev/net/tun` and block devices, and a relay opens none.

systemd works out the list of block devices when the unit starts. A driver that is loaded later is not in it, and a
running unit cannot get it. This is why [`rbd` has to be loaded at boot](../install/index.md#hosts).

??? note "What is left out, and why"

    | Setting | Why not |
    |---|---|
    | `PrivateTmp` | it would hide a state directory or a disk below `/tmp` |
    | `PrivateDevices` | the unit would have no `/dev/kvm`, no `/dev/net/tun` and no disks |
    | `PrivateUsers`, `CapabilityBoundingSet` | Cloud Hypervisor opens devices of root, and sets the MTU of a tap |
    | `SystemCallFilter`, `MemoryDenyWriteExecute`, `RestrictAddressFamilies`, `RestrictNamespaces` | Cloud Hypervisor has seccomp filters of its own. These were not tested with it |

`no-sandbox: true` turns all of it off, for a host where it breaks something.

## Which run is the newest { #epochs }

Each start of a Machine as a new run has a higher number, its epoch. The daemon keeps in `node.json` which ones it had,
also those that were deleted. A late call for an old run is refused, and a deleted instance is never made again.
