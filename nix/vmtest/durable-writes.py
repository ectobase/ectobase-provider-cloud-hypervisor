# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The durable writes and the drain at the pause (test/durablewrites): both
# hosts run this MachineRuntime as a root daemon and map the same RBD images
# with krbd, each mapping a client of its own. The Go test runs on hostA, the
# source of every migration, so it slows and cuts hostA's link to Ceph and
# reads its devices itself; hostB's runtime comes through a forwarded socket.
# hostB also cuts a Ceph client off (7105), while hostA cannot reach Ceph.
# make test-vm-durable-writes puts the binaries in $ECTOBASE_VMTEST_BIN:
# ectobase-ch-machineruntime, ectobase-ch-relay, durablewrites.test.
import os

hosts = [hostA, hostB]
ceph_ready(hosts)
bindir = os.environ["ECTOBASE_VMTEST_BIN"]
only = os.environ.get("ECTOBASE_VMTEST_RUN", "")
ip = {h.name: h.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip() for h in [ceph] + hosts}

# The images: a boot disk with the test guest and a second disk per case.
CASES = ["told", "cached", *(f"mixed{i}" for i in range(1, 6)), "dead", "poweroff", "clean", "delete", "fenced", "off", "gone", "stuck", "again", "mapped", "uncounted", "uncounted-dm", "first"]
device = {h.name: {} for h in hosts}
for h in hosts:
    h.succeed("test -d /sys/module/rbd")
for case in CASES:
    for disk in ["boot", "data"]:
        image = f"{case}-{disk}"
        hostA.succeed(f"rbd create --size 768M --image-feature layering,exclusive-lock rbd/{image}")
        for h in hosts:
            device[h.name][image] = h.succeed(f"rbd device map -o noshare,ms_mode=crc rbd/{image}").strip()
    hostA.succeed(f"dd if=$ECTOBASE_CH_TEST_GUEST/disk.raw of={device['hostA'][case + '-boot']} bs=1M oflag=direct status=none")
hostA.succeed("sync; blockdev --flushbufs /dev/rbd*[0-9]")

# These cases' devices are what the Ceph volume plugin stages: a
# device-mapper device with a linear table over the mapping. Its node is the
# kernel's: those below /dev/mapper are udev's, which a container has not.
for image in [f"{case}-{disk}" for case in ["mapped", "uncounted-dm"] for disk in ["boot", "data"]]:
    under = device["hostA"][image]
    hostA.succeed(f"echo 0 $(blockdev --getsz {under}) linear {under} 0 | dmsetup create --noudevsync ectobase-{image}")
    device["hostA"][image] = "/dev/dm-" + hostA.succeed(f"dmsetup info -c --noheadings -o minor ectobase-{image}").strip()

# The counter-check's boot disk: /dev/ectobase-cached is that krbd device
# for the host, and so for the VMMs, and a plain file for hostA's runtime,
# which then has it opened through the page cache.
hostA.succeed("touch /var/lib/plain")
hostA.succeed(f"mknod /dev/ectobase-cached b $(stat -Lc '0x%t 0x%T' {device['hostA']['cached-boot']})")

hostA.succeed("mkdir -p /tmp/pki && cd /tmp/pki && "
              "openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout ca-key.pem -out ca.pem -subj /CN=migration-ca -days 2 2>/dev/null")
run = "systemd-run --collect -p KillMode=process -p Environment=PATH=/run/current-system/sw/bin"
for h in hosts:
    hostA.succeed(f"cd /tmp/pki && openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout {h.name}-key.pem -out {h.name}.csr -subj /O=ectobase:migration/CN={h.name} 2>/dev/null && "
                  f"printf 'subjectAltName=IP:{ip[h.name]}\\nextendedKeyUsage=serverAuth,clientAuth\\n' > {h.name}.ext && "
                  f"openssl x509 -req -in {h.name}.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial -out {h.name}.pem -days 2 -extfile {h.name}.ext 2>/dev/null")
    for f, mode in [("ca.pem", "0644"), (f"{h.name}.pem", "0644"), (f"{h.name}-key.pem", "0600")]:
        put(h, f"/etc/ectobase/migration/{f}", hostA.succeed(f"cat /tmp/pki/{f}"), mode)
    for b in ["ectobase-ch-machineruntime", "ectobase-ch-relay"]:
        h.copy_from_host(f"{bindir}/{b}", f"/usr/local/bin/{b}")
    fw = h.succeed("echo -n $ECTOBASE_CH_FIRMWARE")
    bind = "-p BindPaths=/var/lib/plain:/dev/ectobase-cached " if h is hostA else ""
    # start-machineruntime starts the daemon; its VMMs and relays are units
    # of their own, so stopping it (systemctl stop) leaves them running.
    put(h, "/usr/local/bin/start-machineruntime",
        "#!/bin/sh\nrm -f /run/ectobase/eri/machine.sock\n"
        f"{run} {bind}--unit=machineruntime /usr/local/bin/ectobase-ch-machineruntime "
        f"--firmware={fw} --cloud-hypervisor=/run/current-system/sw/bin/cloud-hypervisor "
        "--relay=/usr/local/bin/ectobase-ch-relay "
        "--disable-live-migration=false "
        f"--migration-listen=0.0.0.0:7461 --migration-advertise={ip[h.name]}:7461 "
        f"--migration-ca=/etc/ectobase/migration/ca.pem --migration-cert=/etc/ectobase/migration/{h.name}.pem "
        f"--migration-key=/etc/ectobase/migration/{h.name}-key.pem\n", "0755")
    h.succeed("/usr/local/bin/start-machineruntime")
    h.wait_for_file("/run/ectobase/eri/machine.sock")
    h.fail("journalctl -u machineruntime --no-pager | grep 'live migration is unavailable'")

put(hostB, "/usr/local/bin/cut-off", "#!/bin/sh\nread -r addr\nceph osd blocklist add \"$addr\" 2>&1\necho end\n", "0755")
hostB.succeed(f"{run} --unit=cut-off socat -t60 TCP-LISTEN:7105,fork,reuseaddr EXEC:/usr/local/bin/cut-off")
hostB.succeed(f"{run} --unit=fwd-machine socat TCP-LISTEN:7100,fork,reuseaddr UNIX-CONNECT:/run/ectobase/eri/machine.sock")
hostB.wait_for_open_port(7100)
hostA.succeed("mkdir -p /run/hostb")
hostA.succeed(f"{run} --unit=fwd-machine socat UNIX-LISTEN:/run/hostb/machine.sock,fork TCP:{ip['hostB']}:7100")
hostA.wait_for_file("/run/hostb/machine.sock")

put(hostA, "/root/env.json", json.dumps({"cephIP": ip["ceph"], "hostAIP": ip["hostA"], "cutOff": f"{ip['hostB']}:7105",
                                         "hostA": device["hostA"], "hostB": device["hostB"], "cached": "/dev/ectobase-cached"}))
hostA.copy_from_host(f"{bindir}/durablewrites.test", "/root/durablewrites.test")
pick = f"-test.run={shlex.quote(only)}" if only else ""
status, out = hostA.execute("cd /tmp && ECTOBASE_DW_ENV=/root/env.json ECTOBASE_DW_HOST_A=/run/ectobase/eri/machine.sock ECTOBASE_DW_HOST_B=/run/hostb/machine.sock "
                            f"/root/durablewrites.test -test.v -test.count=1 -test.timeout=45m {pick} 2>&1", timeout=2800)
hostA.log(f"=== durablewrites.test (exit {status}) ===\n{out}")
for h in hosts:
    h.log(f"=== {h.name} daemon ===\n" + h.execute("journalctl -u machineruntime --no-pager | tail -150")[1])
hostA.log("=== hostA kernel ===\n" + hostA.execute("dmesg | grep -i 'rbd\\|libceph\\|blocked for' | tail -80")[1])
assert status == 0, "durablewrites.test failed"
# A test binary that skipped everything proves nothing.
assert "--- PASS: Test" in out and "--- SKIP" not in out, "a test was skipped"
for h in hosts:
    h.succeed("! systemctl list-units --all --plain --no-legend 'ectobase-vm-*' | grep .")
