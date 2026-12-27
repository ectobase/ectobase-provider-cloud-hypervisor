---
title: "Storage that does not answer"
description: "What VMs, power off and delete do while a disk is away, and what not to touch on the host"
---

# Storage that does not answer

If the storage of a disk is away, for example Ceph, the requests of the guest wait. So does everything on the host that
needs them to end. **Bring the storage back, and all of this ends by itself.** If the host has lost it for good, the
Machine moves on by [a Fence](https://ectobase.dev/operate/fences/), not by this host.

| You see | Why | What happens when the storage is back |
|---|---|---|
| a VM that does not start, `PENDING` | Cloud Hypervisor waits while it opens the disks | it starts by itself, with Ceph up to 80 seconds later |
| a power off or a delete that does not end | [below](#power-off) | it ends |
| a live move that failed, and a guest that is `PAUSED` | [below](#standstill) | the guest runs on |
| `UNAVAILABLE`, with the name of a disk that has requests outstanding | a VM that was killed still has requests in the kernel. No VM may use the disk before they are done | the VM starts |
| the volume plugin cannot unmap an rbd device: `Device or resource busy` | the same | it is unmapped |

## Do not touch the queue settings { #queue-settings }

!!! danger "While the storage is away"

    Do not write to `/sys/block/rbd*/queue/`. The write waits for every open request, and after it nobody can read the
    settings either. A daemon that reads them hangs in the kernel, and cannot be replaced before the storage answers:

    - with the chart the old pod stays `Terminating`, and the host has no daemon,
    - as a service, a stop lasts until systemd gives up. Then the daemon can start again,
    - a daemon that crashed keeps its port and its state directory, and no new one starts.

    The VMs run on in each case.

**`queue/iostats` has to be 1**, the kernel's default. With 0 the kernel does not count open requests, so the daemon
cannot tell whether a disk is free. It refuses the disk and names the setting. Set it to 1 **once the storage answers
again**.

??? note "Where the count comes from, and what it does not cover"

    The ninth number in `/sys/class/block/<device>/stat` is the number of open requests. For a device-mapper device the
    daemon also asks the devices below it, as long as nothing else uses them. The device that the Ceph plugin makes is
    alone on its rbd device, so it is covered.

    A device-mapper device on a disk that others use too, such as a volume group, is not. Such a disk always has some open
    request, so only the device's own count is left. That one misses requests from a time when its `iostats` was 0. Leave
    it at 1, or set it back only when no request of a killed VM can be left.

## A power off that does not end { #power-off }

1. The guest gets 60 seconds to shut down (`graceful-stop-timeout`).
2. Then the VM is ended by force: Cloud Hypervisor is asked to stop, and killed after 45 seconds. On dead storage it is
   always killed. What the guest had only in its memory is lost.
3. A process that waits in the kernel for a disk does not end by a kill either. The machine stays `PENDING`, and a delete
   answers `the unit has threads left in the kernel`. systemd may call the unit `failed` before.

A stop by force is not taken back. A power on is refused until it is over. If a live move runs, the stop waits for its
end, because until then nobody knows who has the guest.

## A guest that stands still { #standstill }

At the end of a live move Cloud Hypervisor stops the guest and waits up to 30 seconds for each disk. If the storage does
not answer in that time, the move fails. But Cloud Hypervisor then leaves the guest stopped, also when the storage is
back.

The daemon repairs that. The machine is `PAUSED`, and the message of the move says since when and why. The daemon tries
again and again, without a limit, and once the disks answer the guest goes on. It noticed a pause, and no request was
lost. A restart of the daemon changes nothing.

If you do not want to wait, power the Machine off. If the storage is back within 60 seconds, the guest still shuts down
cleanly. Until then no move, attach or detach is done.
