---
title: "Run it as a service"
description: "The daemon as a systemd service of the host instead of a pod: where to get its programs, and the unit"
---

# Run it as a service

The daemon needs no Kubernetes. It can run as a service of the host's systemd, for example if it should not depend on
the kubelet. The VMs are the same in both cases. **[The chart](index.md) is the simpler way:** with a service you
install and update the programs yourself, and for live moves also the certificates.

Do not run both on one host. The second daemon refuses to start.

## 1. Install the programs

There is no package. Everything is in the image, which is signed: the notes of each release have
[its digest and how to verify it](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/releases). You need
Docker or Podman on the host for this step only.

1. Copy Cloud Hypervisor, the firmware and the relay to `/opt/ectobase`, as the chart's init container does:

    ```sh
    image=ghcr.io/ectobase/ectobase-ch-machineruntime:v<version>
    sudo mkdir -p /opt/ectobase /var/lib/ectobase-ch
    sudo docker run --rm -v /opt/ectobase:/opt/ectobase -v /var/lib/ectobase-ch:/var/lib/ectobase-ch \
      --entrypoint ectobase-ch-install-host "$image" --state-dir=/var/lib/ectobase-ch
    ```

2. Copy the daemon, a static binary. The first line of the image's entrypoint is its path there, and the others are the
   three flags with the paths of step 1. You need these for the unit:

    ```sh
    sudo docker inspect -f '{{range .Config.Entrypoint}}{{println .}}{{end}}' "$image"
    c=$(sudo docker create "$image")
    sudo docker cp "$c:$(sudo docker inspect -f '{{index .Config.Entrypoint 0}}' "$image")" /usr/bin/ectobase-ch-machineruntime
    sudo docker rm "$c"
    ```

3. Install `dosfstools` and `mtools` with the host's package manager. The daemon makes the VMs' config disks with them.

## 2. Install the unit

1. Save this as `/etc/systemd/system/ectobase-ch-machineruntime.service`. Put the three flags that you saw into
   `ExecStart`, in place of `--firmware` and `--cloud-hypervisor` there:

    ??? note "ectobase-ch-machineruntime.service"

        ```ini
        --8<-- "deploy/systemd/ectobase-ch-machineruntime.service"
        ```

    !!! danger "Keep `KillMode=process`"

        With it, a stop of the service ends the daemon alone.

2. Start it, and see that it answers:

    ```sh
    sudo systemctl daemon-reload
    sudo systemctl enable --now ectobase-ch-machineruntime
    sudo ectobase-ch-machineruntime probe --ready && echo ready
    ```

The computelet finds it at the same socket as the one of the chart. All flags are in [Commands](../reference/commands.md).

## Update it

Repeat step 1 with the new image, put the new paths into the unit, and restart the service. The VMs run on. Read
[Updates](../operate/update.md) first.

The programs of older versions stay in `/opt/ectobase`, and running VMs still use them. To remove those that no VM
uses, run the install command again **after** the service has restarted with the new paths, with two more arguments:
`-v /run/systemd/transient:/run/systemd/transient:ro` for Docker, and `--units-dir=/run/systemd/transient` at the end.

!!! danger "Not before the restart"

    The command looks at the VMs only, not at your unit. It would remove the programs that your unit still names.

## Certificates for live moves

The chart mounts them from the cell. A service needs four files on the host, and you have to keep them current: the
certificate and key from the Secret `ectobase-migration-<host>`, and `cell-ca.crt` and `number` from the ConfigMap
`ectobase-central-trust`. The comments in the unit have the flags. The daemon reads the files anew for every move, so
it needs no restart. If they are behind, the host becomes
[`TrustBehind`](https://ectobase.dev/operate/repair-host/#a-host-without-the-newest-cas).
