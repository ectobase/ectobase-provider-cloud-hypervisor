---
title: "Clean-up and removal"
description: "What goes by itself, what stays on a host, and how to remove the runtime"
---

# Clean-up and removal

## What stays, and who removes it { #what-stays }

This is the part of the machine runtime in [Who cleans up what](https://ectobase.dev/operate/cleanup/).

| What | It goes | If it stays |
|---|---|---|
| Units and directory of a VM | when the instance is deleted. A delete that was cut off is finished when it is repeated, or when the daemon starts | the cell does not know the VM: [a foreign machine](#foreign-machine) |
| Unit with the daemon's stamp and no record | when the daemon starts | |
| Unit with no stamp, or another one | **never by itself.** The daemon logs it | stop it once nothing needs it |
| Runs in `node.json` | never. The file grows a little with each instance that the host ever had | nothing to do |
| Entry in `promotions.json` | when the same Machine moves live to this host again | nothing to do. One short entry for each such Machine |
| Old versions in `/opt/ectobase` | when the pod starts, once no VM uses them. Other directories there are left alone | restart the pod |
| Files `.tmp-*` in the state directory, after a power cut | **never by itself**, except in a VM's directory | delete them while the daemon is stopped |
| `scratch` in the state directory, of an early version | **never by itself** | delete it once no VM of that version runs |

## A machine that the cell does not know { #foreign-machine }

The Host lists it in `status.inventory.foreignMachines` and takes no new VMs. This can happen after the cell's database
was restored. **First find out whether the VM is in use:**
[Uncertain operations and foreign machines](https://ectobase.dev/operate/repair-host/#uncertain-operations-and-foreign-machines).

To remove it, call the runtime. Stopping the unit is not enough, because the record stays. You need
[grpcurl](https://github.com/fullstorydev/grpcurl) on the host and a checkout of
[ectobase](https://github.com/ectobase/ectobase):

```sh
cd ectobase
eri() { grpcurl -plaintext -unix -import-path eri/proto -proto ectobase/eri/machine/v1alpha1/machine.proto \
  -d "$2" /run/ectobase/eri/machine.sock ectobase.eri.machine.v1alpha1.MachineRuntime/"$1"; }

eri GetMachine '{"id": "<id>"}'      # shows its ref: id, machineId and epoch
eri DeleteMachine '{"ref": {"id": "<id>", "machineId": "<machineId>", "epoch": "<epoch>"}}'
```

!!! danger "This ends the VM at once"

    The guest is not shut down. What it has not written is lost.

## Remove a host { #remove-a-host }

1. Remove it from ectobase first: [Removing a host](https://ectobase.dev/operate/remove-host/#removing-a-host).
2. Take it out of `machineruntime.hosts` and upgrade the release.
3. If the machine is used for something else, delete what is left, as root. **Only once no VM runs:**

    ```sh
    systemctl list-units --all 'ectobase-vm-*'     # has to be empty
    rm -r /var/lib/ectobase-ch /opt/ectobase
    ```

    A host that comes back to the cell as a new one can keep both.

## Uninstall

`helm uninstall` removes the daemons. **The VMs run on, without anybody who controls them**, and the cell takes the hosts
for lost. So drain or delete all Machines of the cell first.
