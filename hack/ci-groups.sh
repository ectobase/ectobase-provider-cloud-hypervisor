# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The groups of hack/ci.sh in this repository: NAME WHEN MINUTES DESCRIPTION. A draft pull request
# runs those with draft. A ready one and main run those with ready too. Once a week main runs all,
# those with weekly too. After the minutes the job is stopped.
#
# The groups vm-* are weekly, as they are slow. On a laptop with 4 CPUs they take 3, 1, 35, 4 and 1 minutes,
# and at most 8 GB of memory. Their machines are VMs, and containers on a hosted runner.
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
vm-cpu       weekly  30  four hosts with different CPUs and kernels in VMs: their groups, and moves by force. Not on GitHub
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

run_vm_e2e() { make test-vm; }
run_vm_paused() { make test-vm-paused-receive; }
run_vm_durable() { make test-vm-durable-writes; }
run_vm_krbd() { make spike-krbd; }
# Containers have the CPU and the kernel of the runner. With VMs as hosts, those on them would be three
# levels deep on a hosted runner, which is too slow.
run_vm_cpu() {
  if [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ]; then
    warn "Not tested" "vm-cpu needs hosts with CPUs of their own: run make ci GROUP=vm-cpu on another machine before a release"
    return
  fi
  make test-vm-other-cpu
}
