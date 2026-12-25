# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The end-to-end test (plan Task 18): both hosts run provider-ceph's krbd
# VolumePlugin and this MachineRuntime as root daemons under the system's
# systemd (cgroup v2: the relays freeze their VMMs, and the daemon's
# freezer check must pass for live migration to be advertised); the Go
# test runs on hostA and reaches hostB's daemons through forwarded sockets.
# Each host serves a probe (ectobase-guests on port 7102) that lists the
# machines whose guest runs there, which the test samples to assert that
# the guest never runs on both hosts. make test-vm puts the binaries in
# $ECTOBASE_VMTEST_BIN: ectobase-ch-machineruntime, ectobase-ch-relay,
# ectobase-ceph-volumeplugin, endtoend.test.
import os

hosts = [hostA, hostB]
ceph_ready(hosts)
bindir = os.environ["ECTOBASE_VMTEST_BIN"]
path = os.environ.get("ECTOBASE_VMTEST_PATH", "")
ip = {h.name: h.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip() for h in hosts}

# The migration CA and one certificate per host, for its IP.
hostA.succeed("mkdir -p /tmp/pki && cd /tmp/pki && "
              "openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout ca-key.pem -out ca.pem -subj /CN=migration-ca -days 2 2>/dev/null")
for h in hosts:
    hostA.succeed(f"cd /tmp/pki && openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout {h.name}-key.pem -out {h.name}.csr -subj /O=ectobase:migration/CN={h.name} 2>/dev/null && "
                  f"printf 'subjectAltName=IP:{ip[h.name]}\\nextendedKeyUsage=serverAuth,clientAuth\\n' > {h.name}.ext && "
                  f"openssl x509 -req -in {h.name}.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial -out {h.name}.pem -days 2 -extfile {h.name}.ext 2>/dev/null")
    for f, mode in [("ca.pem", "0644"), (f"{h.name}.pem", "0644"), (f"{h.name}-key.pem", "0600")]:
        put(h, f"/etc/ectobase/migration/{f}", hostA.succeed(f"cat /tmp/pki/{f}"), mode)

# The cell's CA, and one certificate per host for its volume plugin: it signs
# with it what the host says when it lets go of a volume, and provider-ceph (in
# endtoend.test) verifies that. Its CN names the host as the test's
# HostIncarnations do.
incarnation = {"hostA": "host_a", "hostB": "host_b"}
PLUGIN_PKI = "/etc/ectobase/volumeplugin"
hostA.succeed("mkdir -p /tmp/cell && cd /tmp/cell && "
              "openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout ca-key.pem -out ca.pem -subj /CN=cell-ca -days 2 2>/dev/null")
for h in hosts:
    hostA.succeed(f"cd /tmp/cell && openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout {h.name}-key.pem -out {h.name}.csr "
                  f"-subj /O=ectobase:volume-plugins/CN=system:volumeplugin:{incarnation[h.name]} 2>/dev/null && "
                  f"printf 'keyUsage=digitalSignature\\nextendedKeyUsage=codeSigning\\n' > {h.name}.ext && "
                  f"openssl x509 -req -in {h.name}.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial -out {h.name}.pem -days 2 -extfile {h.name}.ext 2>/dev/null")
    put(h, f"{PLUGIN_PKI}/tls.crt", hostA.succeed(f"cat /tmp/cell/{h.name}.pem"))
    put(h, f"{PLUGIN_PKI}/tls.key", hostA.succeed(f"cat /tmp/cell/{h.name}-key.pem"), "0600")

# ectobase-guests: the machines whose guest runs here, as the runtime's
# tests judge it (pkg/runtime, guestRuns): the VMM's unit runs, and the
# event monitor's last word on the vCPUs is booted or resumed. "end" closes
# a complete answer.
GUESTS = r"""#!/bin/sh
for d in /var/lib/ectobase-ch/vm/*/; do
  [ -d "$d" ] || continue
  id=$(basename "$d")
  [ "$(systemctl show -P SubState "ectobase-vm-$id.service" 2>/dev/null)" = running ] || continue
  ev=$(jq -r 'select(.event == "booted" or .event == "resumed" or .event == "paused" or .event == "shutdown" or .event == "deleted" or .event == "migration-receive-failed") | .event' "$d/events.json" 2>/dev/null | tail -n 1)
  case "$ev" in booted|resumed) echo "$id" ;; esac
done
echo end
"""

run = "systemd-run --collect -p KillMode=process -p Environment=PATH=/run/current-system/sw/bin"
for h in hosts:
    # cgroup v2, which the relays' freeze needs (systemd's FreezeUnit).
    h.succeed("test \"$(stat -fc %T /sys/fs/cgroup)\" = cgroup2fs")
    for b in ["ectobase-ch-machineruntime", "ectobase-ch-relay", "ectobase-ceph-volumeplugin"]:
        h.copy_from_host(f"{bindir}/{b}", f"/usr/local/bin/{b}")
    put(h, "/usr/local/bin/ectobase-guests", GUESTS, "0755")
    h.succeed(f"{run} --unit=volumeplugin /usr/local/bin/ectobase-ceph-volumeplugin --cert-file={PLUGIN_PKI}/tls.crt --key-file={PLUGIN_PKI}/tls.key")
    h.succeed(f"{run} --unit=machineruntime /usr/local/bin/ectobase-ch-machineruntime "
              "--firmware=$ECTOBASE_CH_FIRMWARE --cloud-hypervisor=/run/current-system/sw/bin/cloud-hypervisor "
              "--relay=/usr/local/bin/ectobase-ch-relay "
              # A qualification environment: live migration on, without the
              # min-uptime mitigation, so the deadlock stays visible.
              "--disable-live-migration=false --live-migration-min-uptime=0 "
              f"--migration-listen=0.0.0.0:7461 --migration-advertise={ip[h.name]}:7461 "
              f"--migration-ca=/etc/ectobase/migration/ca.pem --migration-cert=/etc/ectobase/migration/{h.name}.pem "
              f"--migration-key=/etc/ectobase/migration/{h.name}-key.pem")
    h.succeed(f"{run} --unit=probe socat TCP-LISTEN:7102,fork,reuseaddr EXEC:/usr/local/bin/ectobase-guests")
    h.wait_for_file("/run/ectobase/plugins/ceph-volume-plugin.sock")
    h.wait_for_file("/run/ectobase/eri/machine.sock")
    h.wait_for_open_port(7102)
    # The freezer check passed (runtime.New runs it before the socket is
    # served): no warning, and its unit is gone.
    h.fail("journalctl -u machineruntime --no-pager | grep 'live migration is unavailable'")
    h.fail("systemctl is-active ectobase-vm-:freezer-check.service")
# hostB's sockets on hostA.
hostB.succeed(f"{run} --unit=fwd-machine socat TCP-LISTEN:7100,fork,reuseaddr UNIX-CONNECT:/run/ectobase/eri/machine.sock")
hostB.succeed(f"{run} --unit=fwd-volume socat TCP-LISTEN:7101,fork,reuseaddr UNIX-CONNECT:/run/ectobase/plugins/ceph-volume-plugin.sock")
hostB.wait_for_open_port(7100)
hostB.wait_for_open_port(7101)
hostA.succeed("mkdir -p /run/hostb")
hostA.succeed(f"{run} --unit=fwd-machine socat UNIX-LISTEN:/run/hostb/machine.sock,fork TCP:{ip['hostB']}:7100")
hostA.succeed(f"{run} --unit=fwd-volume socat UNIX-LISTEN:/run/hostb/volume.sock,fork TCP:{ip['hostB']}:7101")
hostA.wait_for_file("/run/hostb/machine.sock")
hostA.wait_for_file("/run/hostb/volume.sock")

# The boots that the hosts' generations are of (eri HostIncarnation.generation).
boot = {h.name: h.succeed("cat /proc/sys/kernel/random/boot_id").strip() for h in hosts}
hostA.copy_from_host(f"{bindir}/endtoend.test", "/root/endtoend.test")
env = ("ECTOBASE_CEPH_TEST_CONF=/etc/ceph/ceph.conf ECTOBASE_CEPH_TEST_KEYRING=/etc/ceph/ceph.client.admin.keyring "
       "ECTOBASE_E2E_HOST_A_MACHINE=/run/ectobase/eri/machine.sock ECTOBASE_E2E_HOST_A_VOLUME=/run/ectobase/plugins/ceph-volume-plugin.sock "
       f"ECTOBASE_E2E_HOST_A_PROBE=127.0.0.1:7102 ECTOBASE_E2E_HOST_A_ADDRESS={ip['hostA']} ECTOBASE_E2E_HOST_A_BOOT_ID={boot['hostA']} "
       "ECTOBASE_E2E_HOST_B_MACHINE=/run/hostb/machine.sock ECTOBASE_E2E_HOST_B_VOLUME=/run/hostb/volume.sock "
       f"ECTOBASE_E2E_HOST_B_PROBE={ip['hostB']}:7102 ECTOBASE_E2E_HOST_B_ADDRESS={ip['hostB']} ECTOBASE_E2E_HOST_B_BOOT_ID={boot['hostB']} "
       "ECTOBASE_E2E_CELL_CA=/tmp/cell/ca.pem "
       f"PATH={path}:$PATH")
status, out = hostA.execute(f"cd /tmp && {env} /root/endtoend.test -test.v -test.count=1 -test.timeout=20m 2>&1", timeout=1500)
hostA.log(f"=== endtoend.test (exit {status}) ===\n{out}")
for h in hosts:
    h.log(f"=== {h.name} daemons ===\n" + h.execute("journalctl -u machineruntime -u volumeplugin --no-pager | tail -60")[1])
assert status == 0, "endtoend.test failed"
# Nothing of the test's machines is left on either host.
for h in hosts:
    h.succeed("! systemctl list-units --all --plain --no-legend 'ectobase-vm-*' | grep .")
