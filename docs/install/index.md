---
title: "Install"
description: "What a host needs, and how to install the runtime on it with the Helm chart"
---

# Install

The chart puts one pod on each host of a cell. The pod runs the daemon `ectobase-ch-machineruntime`, which the host's
[computelet](https://ectobase.dev/operate/hosts/#the-computelet) calls. You need [a cell](https://ectobase.dev/operate/cell/#installing-a-cell).
Nothing is installed in central.

The commands call the context of the cell's Kubernetes `cell-a`, as ectobase's guide does. Run them in a checkout of
this repository:

- With [images that you built](https://ectobase.dev/operate/install/#build-from-source), add
  `--set image.tag=<revision>` to each `helm` command.
- With a [release](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/releases), use the chart
  `oci://ghcr.io/ectobase/charts/ectobase-provider-cloud-hypervisor --version <version>` in place of the directory.

## 1. Prepare the hosts { #hosts }

| A host needs | Why |
|---|---|
| Linux on x86-64, with `/dev/kvm` and `/dev/net/tun` | the VMs run on KVM, and their interfaces are taps |
| systemd on cgroup v2 alone, not in its hybrid mode, and Linux 5.2 or later | each VM is a unit with limits. A live move freezes it |
| the D-Bus system bus. Without one, as in kind, set `machineruntime.systemdBus: private` | the daemon starts the units through it |
| `/var/lib/ectobase-ch` on a disk that survives a reboot, on a file system that nothing else fills | the records of the VMs, a few MiB for each. [A full disk is dangerous](../operate/index.md#state-directory) |
| `/opt/ectobase` where programs may be executed (no `noexec`), with about 30 MB for each version | Cloud Hypervisor, its firmware and the relay |
| for Ceph: the kernel module `rbd`, loaded at boot | see below |
| for live moves: TCP port 7461, open to the other hosts | see [Live migration](../operate/live-migration.md) |

The chart brings Cloud Hypervisor and the firmware. Install nothing of that on the host, and no Nix.

1. **Check a host:**

    ```sh
    ls -l /dev/kvm /dev/net/tun
    stat -fc %T /sys/fs/cgroup       # has to print cgroup2fs
    ls /run/dbus/system_bus_socket
    ```

2. **Load `rbd` at boot** on each host that gets disks from Ceph:

    ```sh
    echo rbd | sudo tee /etc/modules-load.d/rbd.conf
    sudo modprobe rbd
    ```

    !!! warning "Before the first VM starts"

        systemd fixes the block drivers that a VM may use when the VM starts. A VM that started before `rbd` was
        loaded can never open a Ceph disk that is added later. This is so for every block driver that is loaded later,
        such as `nbd`. The daemon warns in its log while `rbd` is missing.

## 2. Install the chart { #chart }

1. **Point the computelet at the daemon.** In the values of ectobase's chart for the cell, `cell-a.yaml`, there has to
   be this. The default there is another path:

    ```yaml
    computelet:
      flags:
        machine-runtime-endpoint: unix:///run/ectobase/eri/machine.sock
    ```

2. **Write the values**, `cloud-hypervisor.yaml`. The hosts are those of `cell.hosts`:

    ```yaml
    machineruntime:
      hosts:
        - {name: host-1, node: worker-1}   # the name in ectobase, and the Kubernetes node
      nodeSelector: {ectobase.dev/host: "true"}
      tolerations:
        - {key: ectobase.dev/host, operator: Exists, effect: NoSchedule}
      # flags:
      #   # for local ephemeral disks: the directory of the disks. Only if every host of this release has it
      #   vm-writable-paths: /var/lib/ectobase/local-ephemeral/disks
    ```

    The daemon stays off a host on which a directory of `vm-writable-paths` is missing. Disks that are block devices,
    such as those of Ceph, need no entry.

3. **Install it** in the namespace of the cell's release:

    ```sh
    helm --kube-context cell-a install cloud-hypervisor deploy/helm/ectobase-provider-cloud-hypervisor \
      -n ectobase-system -f cloud-hypervisor.yaml
    ```

4. **See that the daemon of each host is ready:**

    ```sh
    kubectl --context cell-a -n ectobase-system rollout status deployment/cloud-hypervisor-machineruntime-host-1
    kubectl --kubeconfig cell-a-admin.kubeconfig wait host/host-1 --for=condition=Ready --timeout=5m
    ```

    `cell-a-admin.kubeconfig` is that of [a cell admin](https://ectobase.dev/operate/cell/#become-a-cell-admin). If one
    of them does not end, see [When something is wrong](../operate/troubleshoot.md#daemon).

Now [connect the providers](https://ectobase.dev/operate/providers/) of disks and networks, and make
[the first VM](https://ectobase.dev/operate/first-machine/).

!!! note "One release for a host"

    A host belongs to one release of this chart. Two releases on one host would remove each other's programs.

## Add a host later { #add-a-host }

Prepare it, add it to `cell.hosts` and to `machineruntime.hosts`, and upgrade both releases. The daemons of the other
hosts do not restart if nothing else changed.

## Without a pod { #without-a-pod }

The daemon can also run as a systemd service of the host. See [Run it as a service](service.md).
