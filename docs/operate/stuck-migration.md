---
title: "A move that is stuck"
description: "A live move that stays Running at its end: find out who has the guest, and decide"
---

# A move that is stuck

At the end of a live move the source is frozen, and asks the target whether it has the guest. If the answer never comes,
only a person can find out. **As long as the source is frozen, nothing is lost and nothing runs twice.** The guest stands
still.

!!! danger "Until this is solved"

    - **Do not thaw the source** (`systemctl thaw`), and do not kill its relay. The guest could then run on both hosts, on
      the same disks.
    - **Do not restart either host**, and do not stop `ectobase-vms.slice`. The target may have the only copy of the
      guest's memory.

## Is it this case?

The instance of the Machine on the source shows `status.migration` with the phase `Running`. Look at its message:

| The message | What to do |
|---|---|
| "Complete was forwarded to the target and its answer never came back … the source VMM is frozen" | go on [below](#look) |
| "… the source VMM is gone (…): core recovers the VM from its volumes by itself, unless it is rolled forward before …" | **nothing.** After 30 seconds the Machine starts again from its disks. Only if you want to keep the memory, be quicker and [roll forward](#roll-forward) |
| "… and the source resumed the guest: both hosts may have run it" | [recover](#recover), and check the file systems of the guest afterwards |
| another one, or none, and the guest hangs | it can be [the deadlock](live-migration.md#deadlock) |

## Look at both hosts { #look }

[Find the ids](index.md#find-a-vm) of both instances. The one on the source and the one on the target differ.

1. **Is the network between the hosts just slow?** As long as the relay waits, the answer can still come.

2. **On the source**, as root:

    ```sh
    cd /var/lib/ectobase-ch/vm/<source-id>
    ls complete-*        # complete-forwarded, and not complete-acked
    cat relay-status     # the last word of the relay, if there is one
    systemctl show -p ActiveState,FreezerState ectobase-vm-<source-id>.service    # active, frozen
    systemctl status 'ectobase-vm-<source-id>:relay.service'
    ```

    If `complete-acked` is there, the move succeeded and is not stuck.

3. **On the target**, as root:

    ```sh
    cd /var/lib/ectobase-ch/vm/<target-id>
    ls relay-claimed received-paused
    grep -o 'migration-receive-[a-z]*' events.json
    systemctl show -p ActiveState ectobase-vm-<target-id>.service
    ```

| On the target | So |
|---|---|
| `migration-receive-finished`, **and** the unit is `active` | it has the guest, paused: [roll forward](#roll-forward) |
| `migration-receive-finished`, and the unit has ended | the guest's memory is gone: [recover](#recover) |
| `migration-receive-failed`, or nothing | it does not have the guest: [recover](#recover) |
| you cannot reach the host | [recover](#recover) |

## Roll forward { #roll-forward }

The move did succeed, and only the answer was lost. This loses nothing.

!!! warning "Only if the target has the guest"

    Both has to be true: `migration-receive-finished`, and the target's unit is `active`. The command cannot check the
    target.

On the **source** host the programs are in the daemon's pod:

```sh
kubectl --context cell-a -n ectobase-system exec deployment/<release>-machineruntime-<source-host> -- \
  ectobase-ch-machineruntime roll-forward <source-id>
```

It notes the missing answer. The daemon then reports the move as succeeded, and ectobase starts the guest on the target
and deletes the source. With another state directory add `--state-dir=<dir>`. As a service, run the command on the host.

??? note "Without the command"

    Creating the file `complete-acked` in the VM's directory on the source does the same. Its content does not matter.

## Recover { #recover }

The Machine starts again from its disks. What was only in the guest's memory is lost.

1. **Make sure that the target's VM is dead.** On the target host:

    ```sh
    systemctl kill --signal=SIGKILL ectobase-vm-<target-id>.service
    systemctl show -p ActiveState ectobase-vm-<target-id>.service    # no longer active
    ```

    If you cannot reach the host, turn it off by other means, such as its management controller.

    ectobase cuts both runs off at the storage as well. This step does not depend on that.

2. **Order the recovery** of the Machine:
   [Order the recovery of an epoch](https://ectobase.dev/operate/machines/#order-the-recovery-of-an-epoch). It ends the
   move, cuts off the source and the target, and starts the Machine with a new number.

The frozen VM on the source is killed when its instance is deleted, without having run again.
