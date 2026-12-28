<p align="center"><img src="docs/assets/logo.svg" alt="ectobase" width="240"></p>

# ectobase-provider-cloud-hypervisor

Runs the VMs of [ectobase](https://github.com/ectobase/ectobase) on each host of a cell, with
[Cloud Hypervisor](https://www.cloudhypervisor.org), KVM and systemd. The VMs run on while this program restarts or is
updated.

Live migration is **experimental and off by default**:
[a deadlock in Cloud Hypervisor](https://cloud-hypervisor.ectobase.dev/operate/live-migration/#deadlock) is patched here,
but not measured enough yet. Offline moves always work.

**Documentation: [cloud-hypervisor.ectobase.dev](https://cloud-hypervisor.ectobase.dev)**

| You want to | Read |
|---|---|
| know whether it fits | [When to use it](https://cloud-hypervisor.ectobase.dev/#when-to-use-it) |
| prepare hosts and install it | [Install](https://cloud-hypervisor.ectobase.dev/install/) |
| build an image for a VM | [Use](https://cloud-hypervisor.ectobase.dev/use/) |
| update it while VMs run | [Updates and restarts](https://cloud-hypervisor.ectobase.dev/operate/update/) |
| find out why something waits | [When something is wrong](https://cloud-hypervisor.ectobase.dev/operate/troubleshoot/) |
| write another machine runtime | [Surviving a restart](https://cloud-hypervisor.ectobase.dev/how-it-works/restart/) |
| change it | [Contribute](https://cloud-hypervisor.ectobase.dev/contribute/) |

ectobase and this provider are prototypes. Nobody runs them in production yet.

## Build it

[Nix](https://nixos.org/download/) brings every tool:

```sh
nix develop
make build lint test
nix run .#docs-serve   # the documentation, while you edit it
```

## License

[Apache-2.0](LICENSE)
