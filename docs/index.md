---
icon: lucide/cpu
title: "Home"
description: "Runs ectobase's VMs on each host, with Cloud Hypervisor, KVM and systemd"
hide:
  - navigation
  - toc
---

<div class="ectobase-hero" markdown="1">
<div class="ectobase-hero__content" markdown="1">

# VMs with Cloud Hypervisor

The machine runtime of [ectobase](https://ectobase.dev): one small program on each host starts its VMs with
[Cloud Hypervisor](https://www.cloudhypervisor.org) and KVM. Each VM is a unit of the host's systemd, so it runs on
while the runtime restarts or is updated.

[Install :material-arrow-right:](install/index.md){ .md-button .md-button--primary }
[Use](use.md){ .md-button }

</div>
<div class="ectobase-hero__logo" markdown="1">

![The logo of ectobase, an octopus in an astronaut's helmet](assets/logo.svg)

</div>
</div>

| What it does | |
|---|---|
| Start, stop and delete VMs, with UEFI and a serial console | yes |
| Take a disk away from a running VM | yes. [A new one](use.md#disks) arrives with the next power off and on |
| Offline moves: the VM stops, and starts on another host | yes |
| [Live moves](operate/live-migration.md): the VM keeps running | **experimental, and off by default** |
| Restart or update the runtime while VMs run | yes, [the VMs notice nothing](operate/update.md) |

The disks and networks come from other providers, such as
[Ceph](https://github.com/ectobase/ectobase-provider-ceph), [local ephemeral disks](https://local-ephemeral.ectobase.dev)
and [EVPN](https://github.com/ectobase/ectobase-provider-evpn).

## When to use it

Every cell needs a machine runtime on its hosts, and this is the one that ectobase has. It fits if your hosts are
x86-64 machines with KVM and an ordinary Linux with systemd.

It does not fit if

- the hosts have no systemd, such as Talos,
- the VMs need a device of the host, such as a GPU or a virtual function of a network card. Interfaces are tap or
  vhost-user devices only,
- the runtime itself has to encrypt the disks.

## What you need

- An [ectobase](https://ectobase.dev/operate/install/) with a [cell](https://ectobase.dev/operate/cell/). Central has
  no part of this provider.
- On each host `/dev/kvm`, and systemd on cgroup v2. [Prepare the hosts](install/index.md#hosts) has the whole list.

!!! warning "A prototype"

    ectobase and this provider are prototypes. Nobody runs them in production yet, and a new version can need
    a new installation. [Status and limits](https://ectobase.dev/get-started/status/) says what works.
