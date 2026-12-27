# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The groups of hack/ci.sh in this repository: NAME WHEN MINUTES DESCRIPTION. A draft pull request
# runs those with draft. A ready one and main run those with ready too. Once a week main runs all,
# those with weekly too. After the minutes the job is stopped.
#
# The groups vm-* are weekly, as they are slow. Their hosts are VMs, and on a hosted runner containers
# (hosts_in_containers), but for vm-durable: a runner is a VM itself, so its guests are VMs in VMs in a
# VM there, which works with an Intel processor only (can_nest). On a laptop with 4 CPUs they take 3, 1,
# 35 and 4 minutes, and at most 8 GB of memory.
# shellcheck disable=SC2034 # hack/ci.sh reads it
groups='
lint         draft   30  linters, workflows, scripts
generated    ready   30  generated files, go.mod, go.sum and the vendor hash are current
nix          ready   45  the chart, the host bundle, the documentation, all packages, the image starts
govulncheck  ready   20  known vulnerabilities that the Go code calls
unit         ready   40  every Go test, with real VMs in units of the systemd of the user
vm-e2e       weekly  60  two hosts and Ceph in VMs: live, cancelled and offline moves
vm-paused    weekly  60  two hosts in VMs: a guest that arrives runs only after Promote
vm-durable   weekly  120 two hosts and Ceph in VMs: storage that does not answer, and writes that are done
vm-krbd      weekly  60  two hosts and Ceph in VMs: Cloud Hypervisor alone moves a guest with a krbd disk
'

# A test whose environment is missing fails here instead of being skipped.
run_unit() {
  if [ -n "${GITHUB_ACTIONS:-}" ]; then prepare_runner; fi
  export ECTOBASE_CH_REQUIRE_INTEGRATION=1
  suite -timeout 30m -- ./...
}

# prepare_runner gives the user of a hosted runner what a login on a desktop has: a systemd of its own,
# and user namespaces, which Ubuntu allows only to programs with an AppArmor profile.
prepare_runner() {
  sudo loginctl enable-linger "$(id -un)"
  XDG_RUNTIME_DIR=/run/user/$(id -u)
  export XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS=unix:path=$XDG_RUNTIME_DIR/bus
  for _ in $(seq 30); do if [ -S "$XDG_RUNTIME_DIR/bus" ]; then break; fi; sleep 1; done
  if [ -e /proc/sys/kernel/apparmor_restrict_unprivileged_userns ]; then
    sudo sysctl --quiet kernel.apparmor_restrict_unprivileged_userns=0
  fi
}

run_vm_e2e() { hosts_in_containers; make test-vm; }
run_vm_paused() { hosts_in_containers; make test-vm-paused-receive; }
run_vm_durable() { can_nest; make test-vm-durable-writes; }
run_vm_krbd() { hosts_in_containers; make spike-krbd; }

# hosts_in_containers makes the hosts of a VM test containers on a hosted runner, and only there. The
# runner is a VM itself: with VMs as hosts their guests are VMs in VMs in a VM, which is too slow with an
# AMD processor. The hosts share the kernel of the runner then.
hosts_in_containers() {
  local modules=(rbd dm_mod sch_netem sch_prio sch_ingress cls_u32 act_police bridge veth tun) m missing=()
  if [ "${RUNNER_ENVIRONMENT:-}" != github-hosted ]; then return; fi
  say "$(sed -n 's/^model name.*: //p;T;q' /proc/cpuinfo), Linux $(uname -r), the hosts are containers"
  for m in "${modules[@]}"; do sudo modprobe --dry-run --quiet "$m" || missing+=("$m"); done
  if [ ${#missing[@]} != 0 ]; then
    say "not in the kernel's basic package: ${missing[*]}"
    sudo apt-get update --quiet=2
    sudo DEBIAN_FRONTEND=noninteractive apt-get install --yes --quiet=2 "linux-modules-extra-$(uname -r)"
  fi
  sudo modprobe --all "${modules[@]}"
  # Each host has a systemd, and the default is 128.
  sudo sysctl --quiet fs.inotify.max_user_instances=8192
  # Docker drops what the machine forwards, on bridges too if this module is loaded.
  if [ -e /proc/sys/net/bridge/bridge-nf-call-iptables ]; then
    sudo sysctl --quiet net.bridge.bridge-nf-call-iptables=0 net.bridge.bridge-nf-call-ip6tables=0
  fi
  export VMTEST_HOSTS=containers
}

# can_nest ends the group on a hosted runner with an AMD processor. A guest needs more than 5 minutes to
# boot there, and 12 seconds with an Intel processor, with the firmware or without. With AMD, KVM asks
# Hyper-V to flush the TLB at each entry into a nested guest and at each exit. GitHub does not let us
# choose the processor.
can_nest() {
  [ -n "${GITHUB_ACTIONS:-}" ] && [ -d /sys/module/kvm_amd ] || return 0
  # shellcheck disable=SC2154 # hack/ci.sh sets group
  did_not_run "This runner has an AMD processor ($(sed -n 's/^model name.*: //p;T;q' /proc/cpuinfo)), on which guests three levels deep are too slow for these tests. On main it starts again by itself, five times at most, to get another runner. Or run it on your own machine: make ci GROUP=$group"
}
