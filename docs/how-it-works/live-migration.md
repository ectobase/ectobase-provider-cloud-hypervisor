---
title: "Live migration inside"
description: "The relays, the one-time token, the frozen source and the guest that arrives paused"
---

# Live migration inside

How ectobase decides on a move, and what it does with disks and networks, is in
[Moving a Machine](https://ectobase.dev/how-it-works/migration/). This page is about the two hosts. To turn it on, see
[Live migration](../operate/live-migration.md), and for a move that hangs [A move that is stuck](../operate/stuck-migration.md).

**The aim: the guest never runs on both hosts.** Cloud Hypervisor alone does not promise that. If the connection breaks at
the very end, the source starts the guest again, although the target may have it
([cloud-hypervisor#9208](https://github.com/cloud-hypervisor/cloud-hypervisor/issues/9208)). So a small program on each
side, the relay, reads the stream and holds both back.

```mermaid
sequenceDiagram
  participant S as source VM
  participant RS as relay on the source
  participant RT as relay on the target
  participant T as target VM
  Note over RT,T: PrepareMigration:<br/>waits, with a one-time token
  RS->>RT: TLS 1.3, token
  S->>T: memory and state, through both relays
  S->>RS: Complete
  Note over S,RS: freezes the source,<br/>notes complete-forwarded
  RS->>RT: Complete
  RT->>T: CompletePaused
  T->>RT: OK
  Note over RT,T: notes received-paused.<br/>The guest does not run
  RT->>RS: OK
  Note over S,RS: notes complete-acked,<br/>thaws the source, which ends
  Note over T: Promote:<br/>now the guest runs
```

## The connection { #connection }

1. The target's daemon starts a Cloud Hypervisor that receives, and a relay. It makes a one-time token and answers with
   the endpoint `ch-migrate://<address>:7461/<token>?guest=<checksum>&relay=3`. The checksum is of
   [what a guest gets there](#kept), and `relay` is the version of the protocol that this relay speaks.
2. The source's daemon starts its relay and tells the VM to send to it.
3. The source's relay connects to port 7461 of the target and sends one line in the clear,
   `ECTOBASE-CH-MIGRATE/3 <SHA-256 of the token>`. The target's daemon hands the connection to the right relay. This is the
   only port that a host needs.
4. The relays speak TLS 1.3. Each shows the certificate of its host, which has to be of the organization
   `ectobase:migration`. The source also checks the target's address against its certificate.

**The token** is good for one source, one VM and one attempt, for 10 minutes (`migration-token-ttl`). A wrong token is
refused and spends nothing. One that is expired or for another VM ends the relay. A used one is written down and never
accepted again.

!!! note "The token is no secret"

    It is part of the endpoint, which is in the status of the Machine. What keeps others out is the hosts' certificate. So
    keep the keys on the hosts.

The key reaches the relay in the file `relay.json` with mode 0600. The relay deletes it as soon as it has read it. If no
relay took it, the daemon deletes it.

## The source is frozen { #freeze }

When the VM sends `Complete`, the relay freezes its unit with the freezer of cgroup v2. Only then it passes `Complete` on.
A frozen Cloud Hypervisor cannot start the guest again, whatever happens to the relay or the connection.

| Note in the VM's directory | It means |
|---|---|
| `complete-forwarded` | from here on the target may have the guest |
| `complete-acked` | the target has it. The move succeeded |
| `complete-delivered` | the source may be thawed. It reads the answer and ends |

- If the freeze fails within 10 seconds, nothing is sent, the source runs on and the move failed.
- The relay ignores SIGTERM and is the last that the OOM killer takes.
- If the relay dies before `complete-forwarded`, the daemon thaws the VM, and it runs on.
- If no answer comes after `complete-forwarded`, **the source stays frozen until somebody decides**.
- Anything that the relay does not understand before `Complete` ends the move. Then the target has nothing.

At its start the daemon checks the freezer with a small unit, `ectobase-vm-:freezer-check.service`. If it does not work,
the host offers no live moves, and the daemon tries again every 30 seconds.

??? note "A unit that stays `thawing`"

    The source often ends before systemd has heard that its unit is thawed. systemd (seen with 262) then shows the unit as
    `thawing` for good and refuses to stop it. The daemon knows this. It takes such a unit for ended only if systemd says
    that it has no process and no cgroup, and then frees it by one more freeze and thaw.

## The guest arrives paused { #promote }

The target's relay checks each message and turns `Complete` into `CompletePaused`, a command of Cloud Hypervisor that
takes the guest over without running it. Anything unknown ends the reception. The source hears of the success only once
`received-paused` is on the target's disk.

Then ectobase moves the network and the disks, and calls `Promote`. Nothing else starts the guest: no restart of the
daemon, no power on (it answers `PROMOTION_REQUIRED`).

| State of the reception | State of the machine | |
|---|---|---|
| `PREPARING`, `RECEIVING` | `AWAITING_MIGRATION` | waits for the source, or receives |
| `RECEIVED_PAUSED` | `PAUSED` | has the guest. It does not run |
| `PROMOTING` | `PAUSED`, then `RUNNING` | a `Promote` is under way |
| `PROMOTED` | `RUNNING` | the guest runs here |
| `LOST` | `TERMINATED` | the VM ended before. The memory of the guest is gone, and the Machine starts again from its disks |

A `Promote` can be repeated. It is noted before the guest is resumed, and afterwards in `promotions.json`, so also a
repetition after the VM was deleted gets the right answer.

## How the end is found out { #outcome }

| The daemon finds | The move |
|---|---|
| `complete-acked`, or the event `migration-finished` | succeeded |
| `complete-forwarded` without `complete-acked` | goes on. After a minute without an answer its message says [what to do](../operate/stuck-migration.md) |
| no `complete-forwarded`, the relay ended, and the guest demonstrably runs or stands still, or the VM is gone | failed, or cancelled after a cancel |
| no `complete-forwarded`, the relay ended, and the events do not say what became of the guest | goes on, with a message. The daemon does nothing to the VM |
| no `complete-forwarded`, but the VM was emptied after the send began | goes on, and ectobase recovers the Machine |

"Failed" says that nothing was handed over and never will be. It does not say that the guest runs. That is the state of
the machine.

While a VM moves, its devices do not change: attach and detach wait. A detach that the guest has not finished also holds
back a move.

**A repeated `PrepareMigration`** of the same attempt gets the same endpoint. One of another attempt takes over a target
that still waits, and is a `CONFLICT` once a source has connected.

**A cancel** never cuts the stream. It asks Cloud Hypervisor. Before `Complete` the guest runs on at the source.
Afterwards the move goes to its end.

## Which hosts fit together { #migration-group }

A guest looks at its CPU when it boots and relies on that until it ends. So a new host has to give it the same. Each host
reports a migration group, and ectobase moves live only within one. It is a checksum of what is in this table. Any
difference makes another group, and between groups a VM moves offline.

| What has to be equal | What could happen otherwise | Where it is from |
|---|---|---|
| the CPU features that KVM offers a guest, and the size of its physical addresses | the guest uses an instruction that is not there, or has memory that the new host cannot address | KVM |
| the feature registers `ARCH_CAPABILITIES`, `PERF_CAPABILITIES`, `DE_CFG` and `PLATFORM_INFO` | the guest does not guard against a flaw that the new CPU has | KVM |
| the list of registers that KVM saves, and the size of the saved CPU state | a register is lost without an error, or the state does not fit | KVM |
| KVM's setting `ignore_msrs` | an access that was ignored becomes an error in the guest | `/sys/module/kvm/parameters` |
| the CPU's vendor, family, model and stepping | the guest works around the flaws of another CPU | `/proc/cpuinfo` |
| the versions of Cloud Hypervisor and of the relays' protocol, now 3, and the firmware | the new host does not understand what is sent | the provider |

**The versions of the kernel and of the microcode are not in it.** What they change for a guest shows in KVM's answers. Two
hosts with different kernels are in one group if KVM answers the same on both.

**A host without a group** offers no live moves. Its VMs run, and move offline. That is so if

- something in the table cannot be read,
- its CPUs are not all equal, in their features, address size or microcode for example,
- KVM cannot scale the clock (TSC) of a guest on it. The guest's clock would run wrong if it came from a host with another rate.

The daemon asks only when it starts, so restart it after you change `ignore_msrs` or load a new microcode on a running host.
It logs every part as text (`a part of the migration group`). So the logs of two hosts show why they are not in one group.

### What a VM keeps { #kept }

A host can come into another group while its VMs run, by an update for example. The guests go on to rely on what they found.
So when the daemon starts a Cloud Hypervisor, it writes a checksum of what KVM and the CPU gave it, and of the version of Cloud
Hypervisor, into the record of the VM. The endpoint of a target has the same checksum of the target. The source's daemon
compares the two before it starts or sends anything. If they differ it refuses. The VM runs on and can move offline, and then
it has what its new host gives.

**The firmware and the relays are not in this checksum**, only in the group of the host. The guest has its firmware in its
memory, and takes that along. When it reboots after the move, it boots the firmware of its new host. The relays are always
those of the daemons of now, with one exception: a target that was prepared just before an update of its daemon still has the
relay from before. So the endpoint names the version of that relay, and the source refuses if its own is another one.

Cloud Hypervisor checks again at the target that no CPU feature is missing, before it sends the memory. It does not check the
registers, the size of addresses or the CPU's model. If the addresses have another size, the move fails late, when the target
builds the devices: the guest stands still until then, and runs on at its old host.
[A test](../contribute.md#ci) moves guests between such hosts by force, and shows this.
