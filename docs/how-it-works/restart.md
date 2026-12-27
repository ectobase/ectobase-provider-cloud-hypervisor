---
title: "Surviving a restart"
description: "For authors of another machine runtime: how this one keeps VMs running while it is restarted or replaced"
---

# Surviving a restart

This page is for you if you write another machine runtime. ectobase expects that VMs run on while the runtime is
restarted ([the contract](https://ectobase.dev/reference/eri/machine-runtime/)). It shows how this one does it, and which mistakes it
guards against. For the steps of an update see [Updates](../operate/update.md).

## The rule

**The daemon owns no VM.** It holds no process, no open file and no memory that a VM needs. All that it knows is on disk
before it acts, and everything else it asks the VM and systemd. Then a restart is nothing special: a daemon that starts
reads, looks, and goes on.

## 1. Let something else be the parent

Each VM is a transient unit of systemd, started over D-Bus. If the daemon were the parent, its end could take the VMs
along, and in a pod it surely would, as the kubelet ends all processes of the pod.

- The unit has its own cgroup and limits. An OOM kill of the daemon ends no VM.
- `RemainAfterExit=yes` keeps the unit of a VM that ended. The daemon can still read why.
- There is no `Restart=`. Only the cell may start a run again.
- The binary's path is resolved through links when the daemon starts, and each version has a directory of its own. An
  update never replaces a file that a VM runs from.

The consequence is that every path has to exist **on the host**, not only in the daemon's container: Cloud Hypervisor, the
firmware, the relay and the state directory. The chart's init container copies them there.

## 2. Hand over what cannot be opened again

A tap is passed as an open descriptor to Cloud Hypervisor, and then the daemon closes its own. The API, the console and
the events are files in the VM's directory with fixed names, so a new daemon finds them without having been told.

## 3. Write down first, then act

Each step that must not happen twice, or must not be forgotten, is in the record before it begins:

| Before | the record says | so that a new daemon |
|---|---|---|
| a boot | that a boot was sent | tells "never ran" from "ran, and shut itself down" |
| an attach | the device and its `attachment_id` | finishes only its own attach |
| a power off | that the VM shall be off | goes on with it |
| a stop by force | that it began | does not take it back, also if a power on comes |
| `Promote` of a guest that arrived | that it is being resumed | resumes it once, and never by accident |

Then it does not trust the record alone. What really happened comes from the VM's events and from systemd.

**An exit status is no evidence.** A VM that is gone may have moved away, crashed, or been killed. Only a positive sign
counts, such as the event `migration-finished`. If there is none, the daemon says that it does not know.

## 4. Recognise your own units

A daemon that starts looks for units with its prefix (`unit-prefix`) in its slice (`slice`):

| It finds | It does |
|---|---|
| a unit with a record | takes it over |
| a record without a running unit | reports the VM as `TERMINATED` |
| a unit without a record, stamped with its state directory | kills it. A create was interrupted |
| a unit without a record, with no stamp or another one | logs it, and leaves it alone |

The stamp is in the unit's `Description`: `ectobase VM <id> @stamp=<state-dir>`. The third line is dangerous without
it: a daemon with the wrong or an empty state directory would kill every VM of the host. For the same reason it

- **refuses to start if units run and `node.json` is missing**: the disk is not mounted, or the flag is wrong,
- holds a lock on the state directory, so there is only one daemon for it,
- refuses a socket on which another daemon still answers, and looks at that before it touches a unit.

Two runtimes on one host need different prefixes **and** different slices, because one prefix can begin with the other.

## 5. Say who you are, and answer early

- `GetInfo` and `Probe` carry an `instance_id` that is new at each start. The computelet sees by it that the daemon
  restarted.
- The socket exists only once the daemon can answer.
- Repeated calls get the same answer as before. The computelet repeats everything after a restart, so each call has to be
  safe to repeat.
- Liveness asks the daemon alone. Readiness also asks systemd. If liveness did, a slow systemd would restart the daemon in
  a loop.

## 6. Keep long work out of the daemon

A live move takes minutes. Its two halves are programs of their own, `ectobase-ch-relay`, each in a unit beside the VM.
The stream does not run through the daemon, so a restart does not cut it. The relay writes how far it got into small
files, and the daemon reads those ([Live migration inside](live-migration.md)).

Work that waits for a guest or for storage, such as a stop, starts again from the record. A one-time token that was
used is written down, so a new daemon does not accept it a second time.

## What a restart does not survive

- **A reboot of the host.** It ends the VMs, and the daemon must not start them again.
- **A console session.** It runs through the daemon, and has to be opened again.
- **The measured uptime of a guest**, which lives in memory. After a restart the daemon counts it from the last event it
  can prove, so a live move can wait [10 seconds](../operate/live-migration.md#limits) once more.

## Test it

ectobase has a [conformance suite](https://ectobase.dev/contribute/testing/) for machine runtimes. This provider runs
it against real VMs, and its own tests restart the daemon in the middle of boots, stops and moves
([`pkg/runtime`](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/tree/main/pkg/runtime)).
