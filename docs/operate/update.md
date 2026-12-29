---
title: "Updates and restarts"
description: "Update the runtime while VMs run, restart the daemon, and restart a host"
---

# Updates and restarts

The VMs do not notice that the daemon restarts or is replaced. They go on with the Cloud Hypervisor that they started
with, and the new version is beside the old one on the host.

| You | The VMs |
|---|---|
| restart or update the daemon | run on |
| restart the kubelet, or delete the pod | run on |
| [restart a host](#restart-a-host) | **end.** Drain the host first |

## Update the chart { #update }

A new version replaces the pods of **all hosts of the release at once**. While a pod is replaced, its host takes no
orders: no VM starts, stops or moves there. The daemon must be back before the cell takes the host for lost and starts
its VMs elsewhere. That is after the lease (40 seconds) and
[`hostGracePeriod`](https://ectobase.dev/operate/cell/#when-a-host-is-lost-and-when-it-is-back). What takes time is the
download of the image, so do that before.

1. **Read the release notes**, and see that no live move is under way or [stuck](stuck-migration.md).
2. **Pull the new image on every host**, as root:

    ```sh
    crictl pull ghcr.io/ectobase/ectobase-ch-machineruntime:v<version>
    ```

3. **Upgrade** with the values that you installed with:

    ```sh
    helm --kube-context cell-a upgrade cloud-hypervisor \
      oci://ghcr.io/ectobase/charts/ectobase-provider-cloud-hypervisor --version <version> \
      -n ectobase-system -f cloud-hypervisor.yaml
    ```

4. **Wait for each host:**

    ```sh
    kubectl --context cell-a -n ectobase-system rollout status deployment/cloud-hypervisor-machineruntime-host-1
    kubectl --kubeconfig cell-a-admin.kubeconfig get hosts
    ```

    The daemon first takes over its VMs. It has 5 minutes for that before the kubelet restarts it.

To go back, install the version before in the same way.

??? note "Try a version on some hosts first"

    Give those hosts a release of their own. Take them out of `machineruntime.hosts` of the first release, upgrade it,
    and then install the second release with only these hosts. A host must never be in two releases: each would remove the
    other's programs. Between the two steps the host has no daemon, so pull the image before.

### When the VMs get the new Cloud Hypervisor

A VM keeps its Cloud Hypervisor for the whole run. To bring all to the new version, drain the hosts one after another,
as each move is a new run. **A power off and on is not enough:** the unit and its process stay, and only the guest starts
again. A power cycle or a reboot inside the guest uses the new firmware.

Old versions stay in `/opt/ectobase` while a VM uses them. The next start of the pod after that removes them.

!!! warning "With live migration"

    Hosts with different versions of Cloud Hypervisor or of the firmware are in different
    [groups](../how-it-works/live-migration.md#migration-group). Between them VMs move only offline until all hosts
    are updated. Live moves also need exactly the tested version, v55.0.0.

    **VMs that run during the update** can move live again once two hosts are updated, if only the firmware or the provider
    is new. A new Cloud Hypervisor is different: a VM keeps the one that it was started with, so it moves offline the next
    time, and live again after that. So does a VM from before the daemon wrote down
    [what it relies on](../how-it-works/live-migration.md#kept). A power off and on does not help, as Cloud Hypervisor runs on.

    A new kernel can also make another group, if KVM offers a guest something else with it. Update the hosts one after
    the other. VMs move live while a host with the old kernel has room, and those of the last such host move offline.

??? note "VMs from before the link `firmware.fd`"

    Early versions gave a VM the full path of the firmware. If that file is gone, a reboot of the guest fails and the VM
    ends. The daemon names such VMs in its log when it starts: `the machine's VM boots its firmware from an absolute
    path`, and whether the file still exists. Move them offline. A power off and on does not help, and a live move takes the old path
    along. Keep the old file until then.

## Restart the daemon

```sh
kubectl --context cell-a -n ectobase-system rollout restart deployment/cloud-hypervisor-machineruntime-host-1
```

You need this only for changed flags or values, and `helm upgrade` does it then. New certificates and CAs need no restart.

## Restart a host { #restart-a-host }

!!! danger "A reboot ends every VM"

    It is like a power cut for them. Data in the memory of a guest is lost, also
    [the only copy of one that is stuck in a live move](stuck-migration.md).

1. Drain it, and wait until all VMs have left:

    ```sh
    kubectl --kubeconfig cell-a-admin.kubeconfig patch host host-1 --type=merge -p '{"spec":{"drain":true}}'
    kubectl --kubeconfig cell-a-admin.kubeconfig wait host/host-1 --for=condition=Drained --timeout=1h
    ```

    If it does not go on, see [A drain that does not go on](https://ectobase.dev/operate/machines/#a-drain-that-does-not-go-on).

2. Restart it. See that `rbd` is loaded again, if you use Ceph.
3. Once it is `Ready`, end the drain with `{"spec":{"drain":false}}`.

**If a host restarted unexpectedly**, there is nothing to do. The daemon reports its VMs as `TERMINATED` and does not
start them. The cell starts each again as a new run, maybe on another host. If the host is away longer than the
grace period, the cell cuts it off and does the same without it.
