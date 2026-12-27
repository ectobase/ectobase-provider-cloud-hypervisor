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

The serial port of the guest, `ttyS0`, goes to the socket `serial.sock` in the VM's directory. ERI has it as `Console`, a
session that carries bytes in both directions.

- **A VM has one session.** A new one takes over, and the one before ends with `CONSOLE_TAKEN_OVER`.
- **A session stays while the VM is off**, and when it starts again. Up to 64 KiB that are typed meanwhile go to the
  guest that comes up.
- **It ends** when the VM is deleted, when [its run](../how-it-works/index.md#epochs) is over, when a live move
  succeeded, and when the daemon restarts. A VM that is the target of a live move has no console before it takes over.

What the guest prints is not stored:

| When | What is kept |
|---|---|
| nobody is connected | the newest 1 MiB, in the memory of Cloud Hypervisor. The next session starts with it |
| a caller does not read | the newest 1 MiB, in the memory of the daemon. The guest never waits for it |
| the VM stops or moves while nobody is connected | nothing of it |

So let the guest write its log to its disk or over the network too.

### Limits { #console-limits }

- **Large data does not belong on the console.** Cloud Hypervisor 55 keeps what the guest did not read yet without a
  limit, and dies once about 192 KiB wait there. The daemon therefore passes on 16 KiB a second, after a first 32 KiB.
  A guest that reads `ttyS0` keeps up with that. **One that does not read it can still lose its VM.**
- **A line feed (`\n`) that arrives alone reaches the guest as a carriage return (`\r`)** with Cloud Hypervisor 55. A
  shell does not notice. A program that reads the terminal in raw mode does.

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
