# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
{
  description = "ectobase-provider-cloud-hypervisor development environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    # Core, for the theme and the build of the documentation. make bump-core moves it with go.mod.
    ectobase = {
      url = "github:ectobase/ectobase/5611b89b60eaaac2c62fab1a624c8aa95843a4fb";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.flake-utils.follows = "flake-utils";
    };
  };

  outputs = { self, nixpkgs, flake-utils, ectobase, ... }:
    # cloud-hypervisor and KVM are Linux only; the test guest is x86_64.
    flake-utils.lib.eachSystem [ "x86_64-linux" ] (system:
      let
        pkgs = import nixpkgs {
          inherit system;
          overlays = [
            (final: prev: {
              cloud-hypervisor = import ./nix/cloud-hypervisor.nix { inherit (prev) cloud-hypervisor; };
            })
          ];
        };
        lib = pkgs.lib;
        ceph = pkgs.ceph;
        testGuest = pkgs.callPackage ./nix/test-guest.nix { };
        vmtest = import ./nix/vmtest { inherit pkgs testGuest; inherit (ectobase.lib) vmtest; };
        k8sSchemas = pkgs.callPackage ./nix/k8s-schemas.nix { };
        # The binaries, the host bundle and the image (nix/packages.nix),
        # tagged with the revision; a dirty tree's ends in -dirty.
        built = import ./nix/packages.nix {
          inherit pkgs;
          rev = self.shortRev or self.dirtyShortRev or "unknown";
        };
      in
      {
        # The integration tests' guest (nix/test-guest.nix).
        packages = built // {
          test-guest = testGuest;
          inherit (pkgs) cloud-hypervisor;
          # The documentation site, with core's theme.
          docs = ectobase.lib.docs.mkSite {
            inherit pkgs;
            name = "ectobase-provider-cloud-hypervisor-docs";
            src = lib.fileset.toSource {
              root = ./.;
              # The pages show the chart's values and the systemd unit.
              fileset = lib.fileset.unions [
                ./zensical.toml
                ./docs
                ./deploy/helm/ectobase-provider-cloud-hypervisor/values.yaml
                ./deploy/systemd/ectobase-ch-machineruntime.service
              ];
            };
          };
        };

        checks.docs = self.packages.${system}.docs;

        # Serves the site while you edit it.
        apps.docs-serve = {
          type = "app";
          program = lib.getExe (ectobase.lib.docs.serve { inherit pkgs; });
        };

        # The tests with several machines (nix/vmtest). The targets test-vm* and spike-krbd of the
        # Makefile build what they need and run them with vmtest.
        checks.vm-spike-krbd = vmtest.mkTest {
          name = "spike-krbd";
          testScript = builtins.readFile ./nix/vmtest/spike-krbd.py;
        };
        checks.vm-e2e = vmtest.mkTest {
          name = "e2e";
          testScript = builtins.readFile ./nix/vmtest/e2e.py;
        };
        # The paused receive across two hosts (test/pausedreceive): a guest
        # of four vCPUs, so the hosts get four cores.
        checks.vm-paused-receive = vmtest.mkTest {
          name = "paused-receive";
          withCeph = false;
          hostModule = { virtualisation.cores = 4; };
          testScript = builtins.readFile ./nix/vmtest/paused-receive.py;
        };
        # Hosts with different CPUs and kernels: the groups that they are in, and what Cloud Hypervisor
        # does with a guest that is moved between them all the same. The last -cpu counts.
        checks.vm-other-cpu = vmtest.mkTest {
          name = "other-cpu";
          withCeph = false;
          needsVMs = "each host has another CPU, and one has another kernel";
          hosts = [ "hostA" "noavx2" "narrow" "newer" ];
          perHost = {
            hostA.virtualisation.qemu.options = [ "-cpu max,+invtsc" ];
            noavx2.virtualisation.qemu.options = [ "-cpu max,+invtsc,-avx2" ];
            narrow.virtualisation.qemu.options = [ "-cpu max,+invtsc,host-phys-bits=off,phys-bits=40" ];
            # Its KVM scales the clock of a guest only with invtsc.
            newer = {
              virtualisation.qemu.options = [ "-cpu max,+invtsc" ];
              boot.kernelPackages = pkgs.linuxPackages_latest;
            };
          };
          testScript = builtins.readFile ./nix/vmtest/other-cpu.py;
        };
        # The durable writes and the drain at the pause (test/durablewrites).
        checks.vm-durable-writes = vmtest.mkTest {
          name = "durable-writes";
          testScript = builtins.readFile ./nix/vmtest/durable-writes.py;
        };
        # The chart's init container (hack/install-host.sh).
        checks.install-host = pkgs.callPackage ./nix/install-host-check.nix {
          inherit (built) ectobase-ch-install-host;
        };
        # hack/test-chart.sh, offline (make test-chart runs it in the dev
        # shell). The defaults lack machineruntime.hosts, which it needs.
        checks.chart = pkgs.callPackage ./nix/chart-check.nix {
          inherit k8sSchemas;
          src = lib.cleanSource ./.;
          chart = "deploy/helm/ectobase-provider-cloud-hypervisor";
          namespace = "ectobase-system";
          golden = "e2e";
          skipDefaults = true;
        };

        devShells.default = pkgs.mkShell {
          packages = with pkgs; [
            go
            golangci-lint
            gnumake
            git
            pkg-config
            cloud-hypervisor # 55.0 with our patch: the VMM, ch-remote
            dosfstools # mkfs.vfat: the config disk
            mtools # mmd, mcopy: the config disk, without mounting
            util-linux # unshare: the tests' network namespace
            qemu_full # qemu-storage-daemon: the vhost-user-blk spike (hack/spike)
            curl # the spike (hack/spike)
            socat # the spike
            ceph # rbd, ceph: the VM tests' cluster tools
            kubernetes-helm
            kubeconform
            # ectoctl of the core above, built when it is first called.
            (writeShellScriptBin "ectoctl" ''exec nix run "path:${ectobase}#ectoctl" -- "$@"'')
          ] ++ lib.optional stdenv.hostPlatform.isLinux (ectobase.lib.vmtest.program { inherit pkgs; }); # make test-vm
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
          # hack/test-chart.sh validates against these.
          ECTOBASE_K8S_SCHEMAS = k8sSchemas;
        };
      });
}
