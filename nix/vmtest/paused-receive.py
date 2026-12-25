# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The paused receive across two hosts (test/pausedreceive; design §4.22.2,
# specs #51-#53). Both hosts run this MachineRuntime as a root daemon under
# the system's systemd, with live migration on over TLS between the relays
# and the --live-migration-min-uptime mitigation at its default (10s). No
# Ceph: each host boots the guest from its own read-only copy of the test
# image, so nothing writable is shared. hostB serves, through socat, a
# probe of a VMM's vCPU threads' CPU time (7104) and a restart of its
# daemon (7103); the Go test runs on hostA and reaches hostB's daemon
# through a forwarded socket. make test-vm-paused-receive puts the binaries
# in $ECTOBASE_VMTEST_BIN: ectobase-ch-machineruntime, ectobase-ch-relay,
# pausedreceive.test.
import os

hosts = [hostA, hostB]
start_all()
for h in hosts:
    h.wait_for_unit("multi-user.target")
bindir = os.environ["ECTOBASE_VMTEST_BIN"]
ip = {h.name: h.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip() for h in hosts}
DISK = "/var/lib/lm/disk.raw"

# The migration CA and one certificate per host, for its IP.
hostA.succeed("mkdir -p /tmp/pki && cd /tmp/pki && "
              "openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout ca-key.pem -out ca.pem -subj /CN=migration-ca -days 2 2>/dev/null")
for h in hosts:
    hostA.succeed(f"cd /tmp/pki && openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout {h.name}-key.pem -out {h.name}.csr -subj /O=ectobase:migration/CN={h.name} 2>/dev/null && "
                  f"printf 'subjectAltName=IP:{ip[h.name]}\\nextendedKeyUsage=serverAuth,clientAuth\\n' > {h.name}.ext && "
                  f"openssl x509 -req -in {h.name}.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial -out {h.name}.pem -days 2 -extfile {h.name}.ext 2>/dev/null")
    for f, mode in [("ca.pem", "0644"), (f"{h.name}.pem", "0644"), (f"{h.name}-key.pem", "0600")]:
        put(h, f"/etc/ectobase/migration/{f}", hostA.succeed(f"cat /tmp/pki/{f}"), mode)

# ectobase-vcpus: reads a machine id, prints "<thread> <utime+stime>" for
# each vCPU thread of its VMM (cloud-hypervisor names them vcpu<N>), then
# "end".
VCPUS = r"""#!/bin/sh
read -r id
pid=$(systemctl show -P MainPID "ectobase-vm-$id.service")
for t in /proc/$pid/task/*; do
  comm=$(cat "$t/comm" 2>/dev/null)
  case "$comm" in vcpu*)
    set -- $(cut -d')' -f2- "$t/stat")
    echo "$comm $(( ${12} + ${13} ))" ;;
  esac
done
echo end
"""

run = "systemd-run --collect -p KillMode=process -p Environment=PATH=/run/current-system/sw/bin"
for h in hosts:
    # cgroup v2, which the relays' freeze needs (systemd's FreezeUnit).
    h.succeed("test \"$(stat -fc %T /sys/fs/cgroup)\" = cgroup2fs")
    for b in ["ectobase-ch-machineruntime", "ectobase-ch-relay"]:
        h.copy_from_host(f"{bindir}/{b}", f"/usr/local/bin/{b}")
    h.succeed(f"mkdir -p $(dirname {DISK}) && cp $ECTOBASE_CH_TEST_GUEST/disk.raw {DISK} && chmod 0444 {DISK}")
    fw = h.succeed("echo -n $ECTOBASE_CH_FIRMWARE")
    daemon = (f"{run} --unit=machineruntime /usr/local/bin/ectobase-ch-machineruntime "
              f"--firmware={fw} --cloud-hypervisor=/run/current-system/sw/bin/cloud-hypervisor "
              "--relay=/usr/local/bin/ectobase-ch-relay "
              # Live migration on; the min-uptime mitigation stays at its
              # default.
              "--disable-live-migration=false "
              f"--migration-listen=0.0.0.0:7461 --migration-advertise={ip[h.name]}:7461 "
              f"--migration-ca=/etc/ectobase/migration/ca.pem --migration-cert=/etc/ectobase/migration/{h.name}.pem "
              f"--migration-key=/etc/ectobase/migration/{h.name}-key.pem")
    # restart-machineruntime: stops the daemon (its VMMs and relays are
    # units of their own and run on) and starts it again; "restarted" once
    # it serves.
    put(h, "/usr/local/bin/restart-machineruntime",
        "#!/bin/sh\nread -r _\n"
        "systemctl stop machineruntime\n"
        "while systemctl is-active -q machineruntime; do sleep 0.1; done\n"
        "rm -f /run/ectobase/eri/machine.sock\n"
        f"{daemon} >/dev/null\n"
        "for i in $(seq 300); do [ -S /run/ectobase/eri/machine.sock ] && break; sleep 0.1; done\n"
        "[ -S /run/ectobase/eri/machine.sock ] && echo restarted\necho end\n", "0755")
    put(h, "/usr/local/bin/ectobase-vcpus", VCPUS, "0755")
    h.succeed(daemon)
    h.wait_for_file("/run/ectobase/eri/machine.sock")
    # The freezer check passed and the VMM is the pinned one: live
    # migration is advertised.
    h.fail("journalctl -u machineruntime --no-pager | grep 'live migration is unavailable'")
    h.succeed(f"{run} --unit=vcpus socat TCP-LISTEN:7104,fork,reuseaddr EXEC:/usr/local/bin/ectobase-vcpus")
    h.succeed(f"{run} --unit=restart socat TCP-LISTEN:7103,fork,reuseaddr EXEC:/usr/local/bin/restart-machineruntime")
    # Listening (a connection would run the services).
    h.wait_until_succeeds("ss -Hltn 'sport = :7103' | grep -q . && ss -Hltn 'sport = :7104' | grep -q .")
# hostB's MachineRuntime socket on hostA.
hostB.succeed(f"{run} --unit=fwd-machine socat TCP-LISTEN:7100,fork,reuseaddr UNIX-CONNECT:/run/ectobase/eri/machine.sock")
hostB.wait_for_open_port(7100)
hostA.succeed("mkdir -p /run/hostb")
hostA.succeed(f"{run} --unit=fwd-machine socat UNIX-LISTEN:/run/hostb/machine.sock,fork TCP:{ip['hostB']}:7100")
hostA.wait_for_file("/run/hostb/machine.sock")

hostA.copy_from_host(f"{bindir}/pausedreceive.test", "/root/pausedreceive.test")
env = ("ECTOBASE_LM_HOST_A_MACHINE=/run/ectobase/eri/machine.sock "
       "ECTOBASE_LM_HOST_B_MACHINE=/run/hostb/machine.sock "
       f"ECTOBASE_LM_HOST_B_VCPUS={ip['hostB']}:7104 ECTOBASE_LM_HOST_B_RESTART={ip['hostB']}:7103 "
       f"ECTOBASE_LM_DISK={DISK}")
status, out = hostA.execute(f"cd /tmp && {env} /root/pausedreceive.test -test.v -test.count=1 -test.timeout=15m 2>&1", timeout=1200)
hostA.log(f"=== pausedreceive.test (exit {status}) ===\n{out}")
for h in hosts:
    h.log(f"=== {h.name} daemon ===\n" + h.execute("journalctl -u machineruntime --no-pager | tail -60")[1])
assert status == 0, "pausedreceive.test failed"
assert "--- PASS: TestPausedReceiveAcrossHosts" in out, "TestPausedReceiveAcrossHosts did not pass"
# Nothing of the test's machines is left on either host.
for h in hosts:
    h.succeed("! systemctl list-units --all --plain --no-legend 'ectobase-vm-*' | grep .")
