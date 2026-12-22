# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The NixOS VM test harness: a single-node Ceph cluster ("ceph") and
# hypervisor hosts ("hostA", "hostB", …) on one VLAN, for the tests that
# need root, krbd or two hosts. The developer's host needs /dev/kvm only:
# the VMs run as the user's processes, and nested KVM lets the hosts run
# cloud-hypervisor.
#
# mkTest { name; hosts ? [ "hostA" "hostB" ]; hostModule ? {}; withCeph ? true; testScript; }
# returns pkgs.testers.runNixOSTest's result (withCeph false: the hosts
# alone, without the Ceph node); its `.driver` runs outside the Nix
# sandbox (make test-vm), where copy_from_host can hand the VMs Go test
# binaries built in the dev shell (the store is shared with the VMs).
#
# The script's prelude (prelude.py; ceph.py with the Ceph node; ch.py)
# defines ceph_ready(), the cloud-hypervisor helpers and more.
# ceph-test-bootstrap.sh is a copy of provider-ceph's
# hack/ceph-test/ceph-test-bootstrap.sh, and the Ceph node and prelude.py
# with ceph.py match provider-ceph's nix/vmtest: a flake cannot take the
# sibling checkout as an input.
{ pkgs, testGuest ? null }:
let
  lib = pkgs.lib;
  cephBootstrap = pkgs.writeShellApplication {
    name = "ceph-test-bootstrap";
    runtimeInputs = with pkgs; [ ceph coreutils gnugrep ];
    text = builtins.readFile ./ceph-test-bootstrap.sh;
  };
  common = {
    networking.firewall.enable = false;
    virtualisation.cores = 2;
    documentation.enable = false;
  };
  cephNode = { config, ... }: common // {
    virtualisation.memorySize = 3072;
    virtualisation.diskSize = 8192;
    environment.systemPackages = [ pkgs.ceph ];
    systemd.services.ceph-test = {
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      environment = {
        MON_IP = config.networking.primaryIPAddress;
        CEPH_OUT = "/var/lib/ceph-test";
        CEPH_DATA = "/var/lib/ceph";
        OSD_SIZE_BYTES = toString (6 * 1024 * 1024 * 1024);
      };
      serviceConfig.ExecStart = "${cephBootstrap}/bin/ceph-test-bootstrap";
    };
  };
  hostNode = extra: { ... }: common // {
    imports = [ extra ];
    virtualisation.memorySize = 2048;
    virtualisation.diskSize = 2048;
    # Nested KVM for cloud-hypervisor; rbd for krbd; device-mapper for
    # provider-ceph's staging of a migration target; netem to slow a link.
    boot.kernelModules = [ "kvm-amd" "kvm-intel" "rbd" "dm_mod" "sch_netem" ];
    environment.systemPackages = with pkgs; [
      ceph cloud-hypervisor socat curl iproute2 dosfstools mtools util-linux jq openssl keyutils lvm2
    ];
    environment.variables = {
      ECTOBASE_CH_FIRMWARE = pkgs.OVMF-cloud-hypervisor.firmware;
    } // lib.optionalAttrs (testGuest != null) { ECTOBASE_CH_TEST_GUEST = "${testGuest}"; };
  };
in
{
  inherit cephBootstrap;
  mkTest = { name, hosts ? [ "hostA" "hostB" ], hostModule ? { }, withCeph ? true, testScript }:
    pkgs.testers.runNixOSTest {
      inherit name;
      nodes = lib.optionalAttrs withCeph { ceph = cephNode; } // lib.genAttrs hosts (_: hostNode hostModule);
      testScript = builtins.readFile ./prelude.py + "\n" + lib.optionalString withCeph (builtins.readFile ./ceph.py + "\n")
        + builtins.readFile ./ch.py + "\n" + testScript;
    };
}
