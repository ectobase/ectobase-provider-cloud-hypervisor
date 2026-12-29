---
title: "Use"
description: "What a VM finds when it boots: firmware, disks, network, console and config disk, and what the guest has to bring"
---

# Use

You make a VM as a Machine in ectobase, as [The first Machine](https://ectobase.dev/operate/first-machine/) shows.
Nothing in a Machine is special to this provider. This page is for whoever builds images: what the guest finds, and
what it has to bring.

## What the guest has to bring { #guest }

| The image needs | Else |
|---|---|
| a boot loader for UEFI | the VM does not boot |
| virtio drivers for disk, network and PCI | it finds no disk or no network |
| something that acts on the ACPI power button, such as systemd-logind | a power off takes 60 seconds, and then ends the VM as a power cut would |
| PCI hot-plug, as every ordinary Linux has it | no disk can be taken away while the VM runs |
| a console on `ttyS0` | the serial console stays empty. There is no graphical one |

## Disks

- The VM boots from the first volume of the Machine. That one cannot be taken away while the Machine exists.
- The other volumes follow, and last a small read-only config disk. Mount disks by label or UUID, not by names such as
  `/dev/vdb`.
- **Each disk has a serial number**, the first 20 characters of its Volume's UID. The guest finds it in
  `/sys/block/vdb/serial`, and with udev the disk as `/dev/disk/by-id/virtio-3829fff8-6ede-4146-a`. It stays the same
  through restarts and moves.
- **A VM can have 29 volumes and interfaces together.** One more waits until another leaves.
- **A disk that you add** arrives with the next power off and on of the Machine. A reboot inside the guest is not
  enough ([why](https://ectobase.dev/operate/volumes/#a-volume-grant-that-was-deleted-by-hand)).
- **A disk that you take away** leaves the VM once the guest has let go of it, which takes Linux about a second. Unmount
  it first. A guest that never lets go keeps the disk until the VM is powered off.
- While the VM moves live, its disks cannot change. Such a change waits until the move is over.

## Network

Each interface is a virtio network card. Which address the guest gets is up to
[the network's provider](https://ectobase.dev/operate/providers/). An interface that you add to a running VM arrives with
its next start.

## The config disk { #config-disk }

Every VM gets a small disk that cloud-init understands as a `NoCloud` seed, with the label `cidata`. It has an
`instance-id` and a `local-hostname`. The instance ID is the UID of the Machine. A direct ERI caller can supply a
hostname; otherwise the local hostname is the Machine UID too. The first values stay the same through restarts and
moves. There is no metadata service.

!!! note "No user data yet"

    A Machine has no field for user data or a guest hostname yet. Put what the VM needs into its image. Its local hostname remains the Machine UID.

??? note "For a program that calls the runtime itself"

    ERI has a `hostname` and user data in the machine's spec. The hostname is one DNS-1123 label of at most 63
    characters. User data is the field `user_data`, up to 1 MiB. The values of the first creation count, and a
    repeated call does not change them. The user data content decides on the format:

    | The content | The disk | What the guest has to look for |
    |---|---|---|
    | Ignition JSON, an object with `ignition.version` | an OpenStack config drive with the label `config-2`: `openstack/latest/user_data` and `meta_data.json` | the platform `openstack` (`ignition.platform.id=openstack` on the kernel's command line, or the image's variant for OpenStack) |
    | anything else, such as cloud-config or a script | a `NoCloud` seed with the label `cidata`: `user-data` and `meta-data` | cloud-init's datasource `NoCloud` |

    The bytes arrive unchanged. cloud-init also reads the config drive, with its datasource `ConfigDrive`.

## CPU and memory

- The VM gets as many virtual CPUs as its class has, rounded up, and as much CPU time as the class says. With `cpu: 500m`
  it sees one CPU, and may use half of it.
- The host does not reserve the memory. It fills as the guest uses it. The VM cannot take more than its class has, plus
  64 MiB for Cloud Hypervisor (`memory-overhead`).
- Neither can change while the VM runs.

## Power

- **`power: "Off"`** presses the power button. After 60 seconds (`graceful-stop-timeout`) the VM is ended by force.
- **A guest that shuts itself down** is `Stopped`.
- **A reboot from inside the guest** keeps the run, and everything it has.
- **A VM that crashed** is not started again by this provider. ectobase does that after 30 seconds, as
  [a new run](https://ectobase.dev/how-it-works/lifecycle/).
