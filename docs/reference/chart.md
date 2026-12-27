---
title: "Chart values"
description: "Every value of the provider's Helm chart, with its default"
---

# Chart values

The chart [`ectobase-provider-cloud-hypervisor`](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/tree/main/deploy/helm/ectobase-provider-cloud-hypervisor)
makes a Deployment for each host in `machineruntime.hosts`. [Install](../install/index.md) shows which values you need, and
[Commands](commands.md) explains the flags.

This is its `values.yaml`:

```yaml
--8<-- "deploy/helm/ectobase-provider-cloud-hypervisor/values.yaml"
```

??? note "What the pod may do"

    It is privileged and on the host's network, because it opens devices of the host and starts units. It does not see the
    processes of the host. It mounts `/dev/kvm`, `/dev/net/tun`, `/run/ectobase`, the state directory and the socket of
    systemd or D-Bus. The init container, which copies the programs to `/opt/ectobase`, runs as root without any
    capability.
