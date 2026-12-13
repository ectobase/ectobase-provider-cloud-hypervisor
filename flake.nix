# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
{
  description = "ectobase-provider-cloud-hypervisor development environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { nixpkgs, flake-utils, ... }:
    # cloud-hypervisor and KVM are Linux only; the test guest is x86_64.
    flake-utils.lib.eachSystem [ "x86_64-linux" ] (system:
      let
        pkgs = import nixpkgs { inherit system; };
        ceph = pkgs.ceph;
        testGuest = pkgs.callPackage ./nix/test-guest.nix { };
        vmtest = import ./nix/vmtest { inherit pkgs testGuest; };
      in
      {
        # The integration tests' guest (nix/test-guest.nix).
        packages.test-guest = testGuest;

        # The NixOS VM tests (nix/vmtest): `nix build .#checks.x86_64-linux.<name>`
        # runs one in the sandbox; make test-vm runs their drivers.
        checks.vm-spike-krbd = vmtest.mkTest {
          name = "spike-krbd";
          testScript = builtins.readFile ./nix/vmtest/spike-krbd.py;
        };
        checks.vm-e2e = vmtest.mkTest {
          name = "e2e";
          testScript = builtins.readFile ./nix/vmtest/e2e.py;
        };

        devShells.default = pkgs.mkShell {
          packages = with pkgs; [
            go
            golangci-lint
            gnumake
            git
            pkg-config
            cloud-hypervisor # 55.0: the VMM, ch-remote
            dosfstools # mkfs.vfat: the config disk
            mtools # mmd, mcopy: the config disk, without mounting
            util-linux # unshare: the tests' network namespace
            qemu_full # qemu-storage-daemon: the vhost-user-blk spike (hack/spike)
            curl # the spike (hack/spike)
            socat # the spike
            ceph # rbd, ceph: the VM tests' cluster tools
          ];
          # The integration tests find the VMM, its firmware and the guest
          # here (internal/chtest).
          ECTOBASE_CH_BINARY = "${pkgs.cloud-hypervisor}/bin/cloud-hypervisor";
          ECTOBASE_CH_FIRMWARE = pkgs.OVMF-cloud-hypervisor.firmware;
          ECTOBASE_CH_TEST_GUEST = "${testGuest}";
          # The end-to-end test links provider-ceph, whose go-ceph needs
          # librados and librbd through cgo.
          buildInputs = [ ceph.dev ceph.lib ];
          CGO_ENABLED = "1";
          CGO_CFLAGS = "-I${ceph.dev}/include";
          CGO_LDFLAGS = "-L${ceph.lib}/lib -Wl,-rpath,${ceph.lib}/lib";
        };
      });
}
