---
title: "Units and files on a host"
description: "What the runtime has on a host, how to find the unit of a VM, and what never to touch"
---

# Units and files on a host

| On the host | What it is |
|---|---|
| `ectobase-vm-<id>.service` | a VM |
| `ectobase-vm-<id>:relay.service` | one half of a [live move](../how-it-works/live-migration.md) |
| `ectobase-vms.slice` | the slice of them all |
| `/run/ectobase/eri/machine.sock` | the socket for the computelet |
| `/var/lib/ectobase-ch` | the [state directory](#state-directory) |
| `/opt/ectobase/<hash>-<name>` | Cloud Hypervisor, the firmware and the relay, a directory for each version |
| in the cell's Kubernetes: `<release>-machineruntime-<host>` | the Deployment of the daemon, one for each host |

!!! danger "Never do this"

    - **Do not stop `ectobase-vms.slice`**, and do not reboot a host with VMs on it. Both end every VM like a power cut.
      [Drain it first](update.md#restart-a-host).
    - **Do not delete `node.json`**, and do not empty the state directory while a VM runs.
    - **Do not thaw a frozen VM** (`systemctl thaw`), and do not kill its relay. The guest could run on two hosts, on the
      same disks. See [A move that is stuck](stuck-migration.md).

## Find the unit of a VM { #find-a-vm }

The `<id>` is not the name of the Machine. This lists each Machine of a cell with its host and its id:

```sh
kubectl --context cell-a get machineinstances -A -o json | jq -r '.items[] | [.metadata.namespace, .metadata.name,
  .spec.hostRef.name, (if .spec.assignmentRef then .metadata.uid
  else .metadata.labels["runtime.ectobase.dev/central-uid"] end)] | @tsv'
```

Then on the host, as root:

```sh
systemctl list-units --all 'ectobase-vm-*'      # every VM and relay
systemctl status ectobase-vm-<id>               # its processes and memory
journalctl -u ectobase-vm-<id>                  # what Cloud Hypervisor printed
cat /var/lib/ectobase-ch/vm/<id>/events.json    # what happened to the VM
```

The daemon's log is in its pod: `kubectl --context cell-a -n ectobase-system logs
deployment/<release>-machineruntime-<host>`. `log-level: debug` shows more.

## The console { #console }

The serial port of the guest, `ttyS0`, goes to the socket `serial.sock` in the VM's directory. ERI has it as `Exec`, for
one session at a time. A second one is refused with `FAILED_PRECONDITION`. The daemon itself holds no copy of what the
guest printed, so let the guest write its log to its disk or over the network too.

## The state directory { #state-directory }

`/var/lib/ectobase-ch` has the directory [`vm/<id>`](../how-it-works/index.md#directory) of each VM, and

| File | What it is |
|---|---|
| `node.json` | [the runs](../how-it-works/index.md#epochs) that the host had |
| `promotions.json` | the guests that arrived here in a live move |
| `lock` | held by the daemon while it runs |

- **It has to stay over a reboot**, and be mounted before the daemon starts. If it is missing while VMs run, the daemon
  refuses to start.
- **Nothing else should fill its disk.** The daemon stops working when it cannot write. And Cloud Hypervisor ignores that
  it could not write an event. A guest that ran and shut itself down could then look as if it never ran, and be started
  again.
- **Its path has at most 27 bytes**, because the paths of sockets are limited.
- Keep it private. It belongs to root with mode 0700, and has the consoles and APIs of all VMs.

[Clean-up](cleanup.md) says what goes by itself.

## Two runtimes on one host

Give each its own `state-dir`, `endpoint`, `unit-prefix` **and** `slice`. A daemon stops units of its prefix in its slice
that it does not know, if they have its stamp. You need this for tests only. ectobase has one machine runtime for a host.
