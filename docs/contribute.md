---
title: "Contribute"
description: "Build and test the provider, which tests run where, and what to know before you change it"
---

# Contribute

The rules are those of ectobase: [Conventions](https://ectobase.dev/contribute/conventions/),
[Testing](https://ectobase.dev/contribute/testing/), [Continuous integration](https://ectobase.dev/contribute/ci/),
[Dependencies](https://ectobase.dev/contribute/dependencies/) and [Release](https://ectobase.dev/contribute/releasing/).
This page has what is different here.

## Build and test

[Nix](https://nixos.org/download/) brings every tool, also Cloud Hypervisor, its firmware and the guest for the tests:

```sh
nix develop
make build lint
make test                     # every test. Those with real VMs are skipped, with the reason, where something is missing
make test-integration         # the same, but a missing thing is a failure
make test-vm                  # two hosts and Ceph in VMs: live, cancelled and offline moves
make test-vm-paused-receive   # two hosts in VMs: a guest that arrives runs only after Promote
make test-vm-durable-writes   # two hosts and Ceph in VMs: storage that does not answer
```

`make test` takes `testargs`, for example `testargs=-count=1`.

**Tests with real VMs** need `/dev/kvm`, the systemd of your user (`systemd --user`) on cgroup v2, and user namespaces
without root. They need no root: their VMs are units of your user, each test host has its own prefix and slice, and the
taps are in a network namespace of their own.

**The `test-vm` targets** need `/dev/kvm` with nested virtualization, and no root either. Each host of the test is a NixOS
VM, in which the runtime runs as root on the system's own systemd.

| You changed | Run |
|---|---|
| a flag or `go.mod` | `make generated` |
| the chart | `make chart-golden`, and read the diff |
| a page | `nix run .#docs-serve` to see it, and `nix build .#docs` to check the links |
| the host bundle or the image | `make test-images` |
| `pkg/migration`, or how a VM is started or stopped | the three `test-vm` targets |

## What CI runs { #ci }

`make ci` lists the groups, and `make ci GROUP=<name>` runs one as CI does. A pull request that is ready for review runs
all but these, which run once a week and [by hand](https://ectobase.dev/contribute/ci/):

| Group | What it runs | On a laptop, with 4 CPUs |
|---|---|---|
| `vm-e2e` | `make test-vm` | 3 minutes, 4 GB of memory |
| `vm-paused` | `make test-vm-paused-receive` | 1 minute, 3 GB |
| `vm-durable` | `make test-vm-durable-writes` | 35 minutes, 8 GB |
| `vm-krbd` | `make spike-krbd`: Cloud Hypervisor without this runtime moves a guest with a Ceph disk | 4 minutes, up to 7 GB |

A runner of GitHub is a VM itself. The hosts of these tests are VMs in it, and their guests are VMs in those. On a runner
with an AMD processor that third level is too slow: a guest needs more than 5 minutes to boot, and 12 seconds on one with
an Intel processor. GitHub does not let us choose the processor. On an AMD runner these groups therefore end at once and
report that they **did not run**, in a warning and in the summary of the run. The job is green all the same, so look for
the warning.

On `main` the workflow then starts those groups again by itself, as they may get another runner. After five runs it
gives up and says so in an issue with the label `did-not-run`. Then start them by hand (**Actions → ci → Run workflow**,
with the names of the groups), or run them on your own machine, which works with both kinds of processor:
`make ci GROUP=vm-e2e`. Do that before a release if a group has not run since the last one, and before you change how VMs
move.

**One test never runs in CI:** `make spike` moves a VM with a vhost-user-blk disk between two Cloud Hypervisors. It is
expected to fail. It shows that a request that is open at the switch is lost, which is why such VMs move offline only.

## Where things are

| Path | What is in it |
|---|---|
| `pkg/runtime` | the daemon: `MachineRuntime` and `Identity` of ERI |
| `pkg/launcher` | the units of systemd |
| `pkg/chapi` | the API of Cloud Hypervisor |
| `pkg/migration` | the relays, the stream of a live move, and the router |
| `pkg/vmstate` | the records on disk |
| `pkg/configdisk`, `pkg/console` | the config disk and the serial console |
| `cmd/` | the daemon and the relay |
| `nix/` | the image, the host bundle, the guest for the tests, and the VM tests in `nix/vmtest` |

[Surviving a restart](how-it-works/restart.md) has the rules that a change must keep. The daemon passes ectobase's
conformance suite with real VMs, which `make test` runs.

## Another version of Cloud Hypervisor { #cloud-hypervisor }

Live moves are allowed with one tested version only, `PinnedVMM` in the code, because the relays read its protocol. The
version comes from nixpkgs, so an update of `flake.lock` can change it. If it does, hosts offer no live moves until the
relays and the `test-vm` targets were checked with the new one.

Live migration can be on by default once a release of Cloud Hypervisor has the fix for
[#9463](https://github.com/cloud-hypervisor/cloud-hypervisor/issues/9463). Then: pin that release, repeat
[the measurements](operate/live-migration.md#deadlock), change the default of `--disable-live-migration`, and remove
`--live-migration-min-uptime`.

## Follow core { #follow-core }

The workflow `bump-core` opens a pull request that moves [core](https://github.com/ectobase/ectobase), at once when core is
released, and each Monday to its newest commit. There is one such pull request, and a newer run updates it. By hand:

```sh
make bump-core generated REV=<a commit of core>
```

This changes `go.mod` and the flake's input together. `go.mod` names a commit of core, also for a release.
To build against checkouts of core and of
[provider-ceph](https://github.com/ectobase/ectobase-provider-ceph) beside this one, run `make dev-workspace`
([Work across the repositories](https://ectobase.dev/contribute/repositories/)). `GOWORK=off` builds without them.

## Images of main { #images }

The workflow `images` publishes the images of the newest commit of `main`, with its short hash as the tag. The
[end-to-end tests](https://e2e.ectobase.dev) pull them. They are not releases, and are deleted after 30 days:
[Images of main](https://ectobase.dev/contribute/ci/#images).

## Known gaps

- There is no launcher for hosts without systemd, such as Talos.
- ERI has no field for how a VM ended. The daemon only logs the exit status.
- `node.json` keeps every run that a host had, and is written anew at each change.
- The daemon does not tell the computelet that a call may be repeated (`eri.ectobase.dev/safe-retry`), and does not look
  at the `generation` of a power order.
