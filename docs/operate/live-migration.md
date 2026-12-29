---
title: "Live migration"
description: "Turn on live moves with Cloud Hypervisor, what they need, and why they are experimental"
---

# Live migration

In a live move the VM keeps running and keeps its memory. Without it VMs move offline: they stop, and start on the other
host. Every installation can do that.

!!! danger "Experimental, and off by default"

    Cloud Hypervisor 55 has [a deadlock](#deadlock) that could hang a VM during a live move. This provider ships a
    patched one, but its live moves were not measured enough yet. Turn them on to try them, not for VMs that matter.

## Turn it on

1. **Let the hosts reach each other** at TCP port 7461 (`machineruntime.migrationPort`). It is the only port. The daemon
   gives the others the IP of its Kubernetes node. If that is not the right address, set `migration-advertise`, and see
   that the certificate has it too: `migrationAddresses` in
   [`cell.hosts`](https://ectobase.dev/operate/live-migration/#turn-it-on).

2. **Turn it on** in the values of this chart, and upgrade the release:

    ```yaml
    machineruntime:
      flags:
        disable-live-migration: false
    ```

3. **Install it beside the cell.** Each pod now mounts the certificate of its host, the Secret `ectobase-migration-<host>`, and
   the CAs of all cells, the ConfigMap `ectobase-central-trust`. The chart of the cell makes both, so this release has to
   be in the same namespace. There is nothing to copy: each host has a certificate from the CA of its own cell, and trusts
   those of all cells. A new certificate needs no restart.

    The pod also starts if they are missing. It then serves its VMs and offers no live moves, and the log says why.

4. **See that the hosts offer it:**

    ```sh
    kubectl --kubeconfig cell-a-admin.kubeconfig get hosts -L runtime.ectobase.dev/live-migration
    ```

    If the label is missing, see [When something is wrong](troubleshoot.md#no-live-moves).

5. Do the rest of [ectobase's list](https://ectobase.dev/operate/live-migration/#turn-it-on): the storage, the classes
   and the network have to allow it too.

## Limits { #limits }

| | |
|---|---|
| Cloud Hypervisor | exactly v55.0.0, which the image has. With any other the host offers offline moves only |
| Two hosts | [the same for a guest](../how-it-works/live-migration.md#migration-group): CPU, what KVM makes of it, firmware and versions. One difference is enough to keep them apart |
| A VM that runs during an update | goes on to move live if only the provider or the firmware is new. With another Cloud Hypervisor, or if KVM offers something else, it moves offline once |
| Disks | block devices such as krbd. With a vhost-user-blk disk a VM moves offline: a request that is open at the switch would be lost. `Auto` finds that out only after 5 minutes |
| While it moves | no disk and no interface is added or removed |
| At the end | the guest stands still while the last of its memory, its disks and its network change over |

## The deadlock { #deadlock }

Cloud Hypervisor can block itself if the guest moves the address of a PCI device (a BAR) at the moment when the send
looks at that device. Upstream it is
[cloud-hypervisor#9463](https://github.com/cloud-hypervisor/cloud-hypervisor/issues/9463).

!!! success "Patched here"

    The Cloud Hypervisor that this provider installs has a [patch](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/tree/main/nix/patches)
    for it, until a release has the fix. The rest of this section is for a VM that still runs an older one: a VM keeps
    the Cloud Hypervisor that it was started with.

The same deadlock could hang a VM when a disk was detached just after it was attached. In a test that does this eight
times, 6 of 72 runs hung, and 0 of 144 with the patch.

**You see:** the guest hangs, and the move stays `Running` without an end. A cancel does nothing.

**What to do:** nothing brings this guest back. End its VM on the **source** host. The target never had it:

```sh
systemctl kill --signal=SIGKILL ectobase-vm-<id>.service
```

The Machine then starts again from its disks after 30 seconds. First make sure that it is this case and not
[a move that is stuck at its end](stuck-migration.md). There the file `complete-forwarded` exists in the VM's directory.
Here it does not.

**How likely is it?** The firmware moves these addresses at each boot, a quarter of a second after the start, and up to
3 seconds on a busy host. So a VM without the patch is safest if it does not move in its first 10 seconds. A guest can
also move an address later, even on purpose, and then hangs itself.

??? note "What was measured"

    First with Cloud Hypervisor 55.0 as it was released, a VM with one CPU and 256 MiB that runs only its firmware, and
    a receiver on the same host:

    | The move began | Moves | Deadlocks |
    |---|---|---|
    | 170 to 230 ms after the boot | 200 | 24 |
    | 0 to 100 ms after the boot | 100 | 0 |
    | 0.5, 1, 2, 5 and 10 s after the boot | 100 each | 0 |
    | 10 s after the boot, on a host with a load of 50 to 60 on 16 CPUs | 200 | 0. 195 finished, and 5 gave no result in 30 seconds for an unknown reason |
    | 10 s after a reboot | 99 | 0 |
    | 10 s after the boot, with a reboot ordered just after the start | 100 | 0 |
    | 10 s after the boot, while the guest moves an address all the time | 51 | **51** |

    0 of 100 is no proof. It means that the rate is likely below 3 percent, under these conditions. The small VM was
    sent before its firmware got to the addresses. A larger one takes longer, and that makes an overlap likelier.

    Then the patched one, in December 2026, against the released one on the same host, which was busy (a load of 10 to
    30 on 16 CPUs). This VM boots Linux, and a move only counts as good if the guest answers at the receiver:

    | The move began | Released: moves | Deadlocks | Patched: moves | Deadlocks |
    |---|---|---|---|---|
    | 170 to 230 ms after the boot | 200 | 1 | 200 | 0 |
    | 170 to 350 ms after the boot | 200 | 17 | 400 | 0 |
    | 0.5 s after the boot | 100 | 4 | 100 | 0 |
    | 1 s after the boot | 100 | 0 | 100 | 0 |
    | 10 s after the boot, while the guest moves its addresses all the time | 20 | **20** | 200 | 0 |
    | the same, and a disk is detached just before | 10 | **10** | 200 | 0 |

    With the patch all 1200 guests ran on at the receiver. The firmware of this VM moves the addresses later, 250 to 500 ms
    after the start, so the first row seldom meets it. In the last row it was already the detach that hung.
    [A test](../contribute.md#cloud-hypervisor) repeats this.

    In a stack dump of the blocked process one thread `vcpu*` is in `AddressManager::move_bar`, and `migration-worker`
    waits for a lock below `notify_started_migration`, `do_memory_migration` or `dirty_log`.

The patched Cloud Hypervisor has passed these measurements, so a guest may move right after its boot. Live moves stay off
by default until VMs with more CPUs and memory, and busier hosts, were measured too.
