---
title: "When something is wrong"
description: "Find what you see, and what to do about it"
---

# When something is wrong

Start with what the cell says about the host and the VM, and then read the daemon's log:

```sh
kubectl --kubeconfig cell-a-admin.kubeconfig get host host-1 -o yaml        # status.conditions
kubectl --context cell-a -n ectobase-system logs deployment/<release>-machineruntime-host-1 -c machineruntime
```

[Find the unit of a VM](index.md#find-a-vm) shows how to get from a Machine to its unit and its files.

## The daemon does not start { #daemon }

| You see | Why | What to do |
|---|---|---|
| The pod stays in `ContainerCreating` | A path is missing on the host: `/dev/kvm`, `/dev/net/tun`, the D-Bus socket, or a directory of `vm-writable-paths` | `kubectl describe pod` names it. [Prepare the hosts](../install/index.md#hosts) |
| `helm`: "machineruntime.hosts is required" | the values have no hosts | [Write the values](../install/index.md#chart) |
| "the state directory … has no node.json, but … units … exist" | The state directory is empty, not mounted, or another one than before | **Do not delete anything.** Mount the disk or correct `state-dir`. The VMs run on |
| "the state directory … is in use by another daemon", or the socket is | There is a second daemon: another release, a service, or an old pod that has not ended | Stop one of them. A pod that stays `Terminating`: [Storage that does not answer](storage.md#queue-settings) |
| `state-dir` is too long | it has more than 27 bytes | choose a shorter one |
| The daemon runs, but the host is not `Ready`, and the computelet cannot connect | The computelet looks at another socket | Set [`machine-runtime-endpoint`](../install/index.md#chart) in the chart of the cell |
| The pod runs and is not ready | systemd does not answer within 2 seconds | Look at the load of the host, and `systemctl status`. The VMs run on, and the pod is not restarted for this |

## A VM does not start or work

| You see | Why | What to do |
|---|---|---|
| It is `Running`, but the guest does not boot | The image has no boot loader for UEFI, or its boot disk is not the first one | [What the guest has to bring](../use.md#guest) |
| It waits, `PENDING` | The storage does not answer, or a killed VM still has requests to its disk | [Storage that does not answer](storage.md) |
| A Ceph disk cannot be attached: `EPERM`, or "Operation not permitted" | `rbd` was loaded after the VM had started | Load it at boot, and move the Machine to a host that had `rbd` before. A power off and on does not help |
| A disk in a file is read-only, or cannot be opened | its directory is not in `vm-writable-paths` | [Add it](../install/index.md#chart). It counts for new runs only, so move the Machine |
| `UNSUPPORTED` | the VM has a device that this runtime does not have | [Devices](../how-it-works/index.md#devices) |
| It ends again and again | the guest or Cloud Hypervisor crashes, or it needs more than its memory | `journalctl -u ectobase-vm-<id>`. `oom-kill` in `systemctl status` means that Cloud Hypervisor needed more than its 64 MiB: raise `memory-overhead`, which counts for new runs |
| It is `TERMINATED` and does not come back | The daemon never starts a VM again. The cell does that after 30 seconds | [Machines that wait](https://ectobase.dev/operate/machines/) |

## A change does not end

| You see | Why | What to do |
|---|---|---|
| A new disk or card is attached but the runtime has seen no [driver activation](../how-it-works/index.md#driver-activation) | The guest may have missed the device, or the event may have been lost | Look for its serial number or MAC address inside the guest. If absent, check the driver and ask the guest to scan again. Never unplug a disk on this hint alone. |
| A disk is not taken away: "the guest has not ejected it yet" | the guest still uses it, or has no PCI hot-plug | Unmount it in the guest, or power the Machine off |
| "no free PCI slot" | the VM has 29 volumes and interfaces already | Take one away |
| A power off takes a minute | the guest does not act on the power button | [What the guest has to bring](../use.md#guest) |
| A power off or a delete does not end at all | a disk does not answer | [A power off that does not end](storage.md#power-off) |
| An attach or detach waits: "is migrating" | the VM moves live | wait until the move is over |
| The Host has `foreignMachines` | the runtime has a VM that the cell does not know | [A machine that the cell does not know](cleanup.md#foreign-machine) |
| The Host has `unresolvedOperations`, with the attach of an interface or a power on that never ends | A call got no answer, and this runtime does not tell the computelet that it may be repeated. It ends when the machine is deleted | [A call that holds only its VM](https://ectobase.dev/operate/repair-host/#a-call-that-holds-only-its-vm) |

## Live moves

### No live moves are offered { #no-live-moves }

The Host has no label `runtime.ectobase.dev/live-migration`. The daemon's log says why:

| Why | What to do |
|---|---|
| it is off, which is the default | [Turn it on](live-migration.md#turn-it-on) |
| the freezer does not work | The host needs systemd on cgroup v2 alone. The daemon checks again every 30 seconds, and needs no restart |
| another Cloud Hypervisor than v55.0.0 | leave the flag `cloud-hypervisor` empty, so that the one of the image is used |
| the host has no migration group | the log says what could not be read, which CPU differs, or that KVM cannot scale the clock. [Which hosts fit together](../how-it-works/live-migration.md#migration-group) |
| a certificate or CA is missing or cannot be read | look at the Secret `ectobase-migration-<host>` and the ConfigMap `ectobase-central-trust`. The Host may be [`TrustBehind`](https://ectobase.dev/operate/repair-host/#a-host-without-the-newest-cas) |

### A live move goes wrong

| You see | Why | What to do |
|---|---|---|
| No host is found, although others are free | The hosts are in different [groups](../how-it-works/live-migration.md#migration-group) | Compare the lines `a part of the migration group` in the logs of two daemons. Update all hosts to one version and one kernel. With different CPUs, move offline |
| "was started with another CPU, KVM or Cloud Hypervisor", or "without a migration group" | the VM runs since before [an update](update.md) | move it offline once |
| "was prepared with a relay of protocol" | the provider was updated in the middle of the move | nothing. The next try prepares a new relay |
| "not yet eligible for live migration" | the guest booted less than 10 seconds ago | nothing. It is tried again |
| It fails, and the log has a TLS or connection error | port 7461 is closed, or the certificate does not have the address | [Turn it on](live-migration.md#turn-it-on), step 1 |
| `Running` without an end, and the guest hangs | the source waits for an answer, or it is the deadlock | [A move that is stuck](stuck-migration.md#is-it-this-case) |
| It failed, and the guest is `PAUSED` | a disk did not answer | [A guest that stands still](storage.md#standstill) |
