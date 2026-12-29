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
make test-vm-other-cpu        # four hosts in VMs with different CPUs and kernels: their groups, and moves by force
```

`make test` takes `testargs`, for example `testargs=-count=1`.

**Tests with real VMs** need `/dev/kvm`, the systemd of your user (`systemd --user`) on cgroup v2, and user namespaces
without root. They need no root: their VMs are units of your user, each test host has its own prefix and slice, and the
taps are in a network namespace of their own.

**The `test-vm` targets** need `/dev/kvm` with nested virtualization, and no root either. Each host of the test is a NixOS
VM, in which the runtime runs as root on the system's own systemd. `nix/vmtest` has the machines and the scripts, and
[Tests with several machines](https://ectobase.dev/contribute/vm-tests/) says how to write one.

| You changed | Run |
|---|---|
| a flag or `go.mod` | `make generated` |
| the chart | `make chart-golden`, and read the diff |
| a page | `nix run .#docs-serve` to see it, and `nix build .#docs` to check the links |
| the host bundle or the image | `make test-images` |
| `pkg/migration`, or how a VM is started or stopped | the first three `test-vm` targets |
| `pkg/guestcpu`, or the version of Cloud Hypervisor | `make test-vm-other-cpu` |

## What CI runs { #ci }

`make ci` lists the groups, and `make ci GROUP=<name>` runs one as CI does. A pull request that is ready for review runs
all but these, which run once a week and [by hand](https://ectobase.dev/contribute/ci/):

| Group | What it runs | On a laptop, with 4 CPUs |
|---|---|---|
| `vm-e2e` | `make test-vm` | 3 minutes, 4 GB of memory |
| `vm-paused` | `make test-vm-paused-receive` | 1 minute, 3 GB |
| `vm-durable` | `make test-vm-durable-writes` | 35 minutes, 8 GB |
| `vm-krbd` | `make spike-krbd`: Cloud Hypervisor without this runtime moves a guest with a Ceph disk | 4 minutes, up to 7 GB |
| `vm-cpu` | `make test-vm-other-cpu` | 1 minute, 4 GB. **Not on GitHub**, see below |

These are [tests with several machines](https://ectobase.dev/contribute/vm-tests/). On your machine the hosts are NixOS
VMs, and on GitHub they are containers. `VMTEST_MACHINES=containers make ci GROUP=vm-e2e` runs one as GitHub does, in a VM.

[Containers share one kernel](https://ectobase.dev/contribute/vm-tests/#containers). So CI does not test a move between two
kernels, each with its own KVM and clock. Every check of the tests runs in both. Each mapped disk has a Ceph client of its
own, also on one kernel, so which host holds the lock, and that an old host is cut off, is tested in CI too.

**`vm-cpu` runs on your machine only.** Its hosts have different CPUs, and containers all have that of the runner. On GitHub
the group says so with a warning, and tests nothing. The processor has to have AVX2 and physical addresses of more than 40
bits. One host has a newer kernel. Whether that puts it into another [group](how-it-works/live-migration.md#migration-group)
depends on the processor, so the log says it and nothing checks it.

**Run all five with VMs before a release, and before you change how VMs move:** `make ci GROUP=vm-e2e`, and the others. It
works with both kinds of processor.

**One test never runs in CI:** `make spike` moves a VM with a vhost-user-blk disk between two Cloud Hypervisors. It is
expected to fail. It shows that a request that is open at the switch is lost, which is why such VMs move offline only.

**CI keeps what Nix built** [in the cache of GitHub Actions](https://ectobase.dev/contribute/ci/#cache): above all our
patched Cloud Hypervisor, which no public cache has. Pull requests read what `main` built. `cache-gc.yml` cleans up.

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

Two more things that the daemon relies on have a test against the real Cloud Hypervisor, which `make test` runs: it serves
one API request after the other (`pkg/chapi/oneatatime_test.go`), and it has 32 PCI slots (`TestNoFreeSlot`). The first is
what makes it safe to repeat an `AttachVolume`.

We patch Cloud Hypervisor (`nix/cloud-hypervisor.nix`): it can hang when a guest moves the address of a device while that
device is detached or the VM moves, [#9463](https://github.com/cloud-hypervisor/cloud-hypervisor/issues/9463). A new
version that the patch does not fit fails to build. Remove the patch when the pinned release has the fix.

`TestMoveWhileABarMoves` (`pkg/chapi`) moves VMs that do this, and detaches a disk of some. Without the patch it hangs.
`make test` moves a few, in less than a minute. More of them, before you remove the patch or take another version:

```sh
ECTOBASE_CH_BAR_MOVES=200 go test ./pkg/chapi -run TestMoveWhileABarMoves -v -parallel 6 -timeout 2h
```

This takes about 15 minutes and 2 GB of memory. `ECTOBASE_CH_BINARY` names another Cloud Hypervisor to compare with.

The patched one has passed [the measurements](operate/live-migration.md#deadlock) with a small VM. Before live migration
is on by default (`--disable-live-migration`), repeat them with more CPUs and memory, and on a busier host.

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
- Only `AttachVolume` and `AttachInterface` are listed as safe to repeat (`eri.ectobase.dev/safe-retry`). The daemon does
  not look at the `generation` of a power order.
- A guest does not see the serial number of a vhost-user disk that ectobase gives it, but the one of the disk's backend.
- A machine has 32 PCI slots. The root, the random device and the config disk take three, so volumes and interfaces
  together can be 29. More would need a second PCI bus.
