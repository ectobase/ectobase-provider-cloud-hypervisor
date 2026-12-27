---
title: "Commands"
description: "The programs of the provider and their flags"
---

# Commands

The chart sets the flags from `machineruntime.flags` ([Chart values](chart.md)). Those with the paths of programs and
certificates it sets by itself.

## ectobase-ch-machineruntime

It runs on each host. This is what it prints with `--help`:

```text
--8<-- "docs/reference/ectobase-ch-machineruntime.txt"
```

- [`roll-forward`](../operate/stuck-migration.md#roll-forward) is for a live move that is stuck.
- `probe` is what the kubelet calls. Without `--ready` it asks only whether the daemon answers, and with it also whether
  systemd does. It ends with 0 if the answer is good.

## ectobase-ch-relay

One half of a live move. The daemon starts it, and nobody else has to:

```text
--8<-- "docs/reference/ectobase-ch-relay.txt"
```

`relay.json` has the host's key for this one move. The relay deletes the file once it has read it.

## ectobase-ch-install-host

The init container of the chart. It copies Cloud Hypervisor, the firmware and the relay to `/opt/ectobase`, and makes the
state directory.

| Argument | Meaning |
|---|---|
| `--state-dir=DIR` | the state directory. It is made if it is missing |
| `--units-dir=/run/systemd/transient` | also remove older versions that no VM uses. Without it only copies that were interrupted are removed |
