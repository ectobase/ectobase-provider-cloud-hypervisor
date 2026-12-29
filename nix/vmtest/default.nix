# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The machines of the tests with several machines: a single-node Ceph cluster ("ceph") and hypervisor
# hosts ("hostA", "hostB", …) on one network. What a test is, and how it runs, is core's
# (lib.vmtest, https://ectobase.dev/contribute/vm-tests/).
#
# mkTest { name; hosts ? [ "hostA" "hostB" ]; hostModule ? {}; perHost ? {}; withCeph ? true; needsVMs ? null; testScript; }
# is a test with these hosts; hostModule is more of their configuration, and perHost.NAME of one. The script's prelude
# (prelude.py; ceph.py with the Ceph node; ch.py) defines ceph_ready(), the cloud-hypervisor helpers
# and more. ceph-test-bootstrap.sh is a copy of provider-ceph's hack/ceph-test/ceph-test-bootstrap.sh,
# and the Ceph node and prelude.py with ceph.py match provider-ceph's nix/vmtest: a flake cannot take
# the sibling checkout as an input.
{ pkgs, vmtest, testGuest ? null }:
let
  lib = pkgs.lib;
  cephBootstrap = pkgs.writeShellApplication {
    name = "ceph-test-bootstrap";
    runtimeInputs = with pkgs; [ ceph coreutils gnugrep ];
    text = builtins.readFile ./ceph-test-bootstrap.sh;
  };
  cephNode = { config, ... }: {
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
  hostNode = {
    virtualisation.memorySize = 2048;
    virtualisation.diskSize = 2048;
    # rbd for krbd; device-mapper for provider-ceph's staging of a migration target; the others to
    # slow, limit or cut a link.
    boot.kernelModules = [ "rbd" "dm_mod" "sch_netem" "sch_prio" "sch_ingress" "cls_u32" "act_police" ];
    environment.systemPackages = with pkgs; [
      ceph cloud-hypervisor socat curl iproute2 dosfstools mtools util-linux jq openssl keyutils lvm2
    ];
    environment.variables = {
      ECTOBASE_CH_FIRMWARE = pkgs.OVMF-cloud-hypervisor.firmware;
    } // lib.optionalAttrs (testGuest != null) { ECTOBASE_CH_TEST_GUEST = "${testGuest}"; };
  };
in
{
  mkTest = { name, hosts ? [ "hostA" "hostB" ], hostModule ? { }, perHost ? { }, withCeph ? true, needsVMs ? null, testScript }:
    vmtest.mkTest {
      inherit pkgs name needsVMs;
      machines = lib.optionalAttrs withCeph { ceph = cephNode; }
        // lib.genAttrs hosts (host: { imports = [ hostNode hostModule (perHost.${host} or { }) ]; });
      testScript = builtins.readFile ./prelude.py + "\n" + lib.optionalString withCeph (builtins.readFile ./ceph.py + "\n")
        + builtins.readFile ./ch.py + "\n" + testScript;
    };
}
