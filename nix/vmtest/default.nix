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
    documentation.enable = false;
  };
  vm = memory: disk: { virtualisation = { cores = 2; memorySize = memory; diskSize = disk; }; };
  # A host that is a container: root on the kernel of the machine that runs the test, with its devices.
  container = {
    # A scope for each container. With --keep-unit they share the cgroups of the driver: the systemd of
    # one host then finds the processes of the other in its units.
    options.virtualisation.systemd-nspawn.options = lib.mkOption { apply = lib.remove "--keep-unit"; };
    config.virtualisation.systemd-nspawn.options = [
      "--capability=all"
      # What the default filter denies: krbd's keys.
      "--system-call-filter=@keyring"
      # The scope allows a few devices only.
      "--property=DeviceAllow="
      "--property=DevicePolicy=auto"
    ];
    # systemd-nspawn shows a part of /sys, read-only, and a /dev of its own. krbd maps an image by
    # writing to /sys, the runtime looks for a module there, and the devices come and go.
    config.systemd.services.kernel-filesystems = {
      wantedBy = [ "sysinit.target" ];
      before = [ "sysinit.target" ];
      unitConfig.DefaultDependencies = false;
      path = [ pkgs.util-linux ];
      serviceConfig = { Type = "oneshot"; RemainAfterExit = true; };
      script = ''
        mkdir -p /run/kernel/sys /run/kernel/dev
        cd /run/kernel
        mount -t sysfs sysfs sys
        mount -o remount,rw sys
        mount -t debugfs debugfs sys/kernel/debug
        mount -t tracefs tracefs sys/kernel/tracing
        mount --bind /sys/fs/cgroup sys/fs/cgroup
        mount -t devtmpfs devtmpfs dev
        for d in pts shm mqueue; do mkdir -p dev/$d; mount --bind /dev/$d dev/$d; done
        mount --bind /dev/console dev/console
        mount --rbind sys /sys
        mount --rbind dev /dev
      '';
    };
    # The devices belong to the udevd of the machine. A container would start systemd's own udevd
    # when /sys is writable in time, and one that starts now and then hides what depends on it.
    config.services.udev.enable = false;
    config.systemd.suppressedSystemUnits = [
      "systemd-udevd.service"
      "systemd-udevd-control.socket"
      "systemd-udevd-kernel.socket"
      "systemd-udevd-varlink.socket"
    ];
  };
  cephNode = { config, ... }: common // {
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
  mkHosts = { name, hosts, hostModule, withCeph, testScript, inContainers }:
    let
      machine = memory: disk: module: { imports = [ module (if inContainers then container else vm memory disk) ]; };
      machines = lib.optionalAttrs withCeph { ceph = machine 3072 8192 cephNode; }
        // lib.genAttrs hosts (_: machine 2048 2048 (hostNode hostModule));
    in
    pkgs.testers.runNixOSTest ({
      inherit name;
      testScript = builtins.readFile ./prelude.py + "\n" + lib.optionalString withCeph (builtins.readFile ./ceph.py + "\n")
        + builtins.readFile ./ch.py + "\n" + testScript;
    } // (if inContainers then { containers = machines; } else { nodes = machines; }));
in
{
  inherit cephBootstrap;
  mkTest = { name, hosts ? [ "hostA" "hostB" ], hostModule ? { }, vmModule ? { }, withCeph ? true, testScript }:
    let args = { inherit name hosts withCeph testScript; };
    in mkHosts (args // { hostModule.imports = [ hostModule vmModule ]; inContainers = false; }) // {
      inContainers = mkHosts (args // { inherit hostModule; inContainers = true; });
    };
}
