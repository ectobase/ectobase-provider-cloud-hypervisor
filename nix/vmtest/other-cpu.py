# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# Hosts that give a guest different things (docs/how-it-works/live-migration.md, #migration-group).
# Compared with hostA, noavx2 lacks a feature of the CPU, narrow has shorter physical addresses, and
# newer has another kernel. First the daemon of each says in which group it is, and why. Then a guest
# moves from hostA to each and from each to hostA by force: Cloud Hypervisor alone, without the daemon,
# which would refuse. That shows what Cloud Hypervisor checks itself, and what only the group protects
# from. Two kernels are in one group only if their KVM answers the same, which depends on the CPU: that
# is logged, not checked.
# The processor needs AVX2 and physical addresses of more than 40 bits.
# make test-vm-other-cpu puts ectobase-ch-machineruntime and ectobase-ch-relay in $ECTOBASE_VMTEST_BIN.
import os

hosts = [hostA, noavx2, narrow, newer]
start_all()
for h in hosts:
    h.wait_for_unit("multi-user.target")
bindir = os.environ["ECTOBASE_VMTEST_BIN"]
ip = {h.name: h.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip() for h in hosts}


def parts(h):
    """What the daemon of h says of its group: the parts, and what a guest keeps of them."""
    for b in ["ectobase-ch-machineruntime", "ectobase-ch-relay"]:
        h.copy_from_host(f"{bindir}/{b}", f"/usr/local/bin/{b}")
    h.succeed("systemd-run --collect --unit=machineruntime -p Environment=PATH=/run/current-system/sw/bin /usr/local/bin/ectobase-ch-machineruntime "
              "--firmware=$ECTOBASE_CH_FIRMWARE --cloud-hypervisor=/run/current-system/sw/bin/cloud-hypervisor "
              "--relay=/usr/local/bin/ectobase-ch-relay --disable-live-migration=true")
    h.wait_for_file("/run/ectobase/eri/machine.sock")
    log = h.succeed("journalctl -u machineruntime --no-pager -o cat")
    h.succeed("systemctl stop machineruntime")
    h.log(log)
    found = {}
    for line in log.splitlines():
        if "migration group" not in line:
            continue
        e = dict(f.split("=", 1) for f in shlex.split(line) if "=" in f)
        if e.get("msg") == "a part of the migration group":
            found[e["part"]] = e["value"]
        elif e.get("msg") == "the migration group":
            found["group"], found["guest"] = e["group"], e["guest"]
    assert "guest" in found, f"{h.name} has no migration group"
    return found


of = {h.name: parts(h) for h in hosts}
for h in hosts[1:]:
    mine, a = of[h.name], of["hostA"]
    differ = sorted(k for k in set(mine) | set(a) if mine.get(k) != a.get(k))
    h.log(f"GROUP {h.name}: differs from hostA in {differ}")
    for k in differ:
        x, y = set(a.get(k, "").split()), set(mine.get(k, "").split())
        h.log(f"GROUP {h.name}: {k}: only hostA {sorted(x - y)}, only {h.name} {sorted(y - x)}")
for h in [noavx2, narrow]:
    assert of[h.name]["cpuid"] != of["hostA"]["cpuid"], f"KVM offers the same on {h.name} and hostA"
    assert of[h.name]["group"] != of["hostA"]["group"] and of[h.name]["guest"] != of["hostA"]["guest"], h.name

for h in hosts:
    h.succeed(f"mkdir -p {VM} && cp $ECTOBASE_CH_TEST_GUEST/disk.raw {VM}/vol-root.raw && chmod 0444 {VM}/vol-root.raw")
cfg = vm_config([{"id": "vol-root", "path": "vol-root.raw", "readonly": True, "image_type": "Raw"}])
cfg["payload"]["firmware"] = firmware(hostA)  # the same path on each


def answers(h, tag):
    """The guest on h computes: a line that echoes what was typed does not count."""
    for _ in range(40):
        send(h, f"echo {tag}-$((40+2))")
        if h.execute(f"sleep 1; grep -aq '{tag}-42' {VM}/serial.out")[0] == 0:
            return True
    return False


def move(src, dst):
    """Boot a guest on src and send it to dst. Returns where it runs then, or "lost", and what the
    source had done with it."""
    ch_start(src)
    api(src, "PUT", "vm.create", cfg)
    serial_attach(src)
    api(src, "PUT", "vm.boot")
    assert answers(src, "BOOTED"), "the guest did not boot"
    ch_start(dst)
    dst.succeed(f"systemd-run --unit=ch-recv --collect curl -sS --unix-socket {VM}/api.sock -X PUT -H 'Content-Type: application/json' "
                "-d '{\"receiver_url\":\"tcp:0.0.0.0:6000\"}' http://localhost/api/v1/vm.receive-migration")
    dst.wait_until_succeeds(f"grep -q migration-receive-ready {VM}/events.json")
    api(src, "PUT", "vm.send-migration", {"destination_url": f"tcp:{ip[dst.name]}:6000"}, check=False)
    src.wait_until_succeeds(f"grep -q 'migration-finished\\|migration-failed' {VM}/events.json", timeout=120)
    sent, got = events(src), events(dst)
    if "migration-failed" in sent:
        where = src.name if answers(src, "STAYED") else "lost"
    else:
        dst.execute(f"timeout 30 sh -c 'until [ -S {VM}/serial.sock ]; do sleep 0.2; done'")
        dst.execute(f"timeout 30 sh -c 'until grep -q migration-receive-finished {VM}/events.json; do sleep 0.2; done'")
        serial_attach(dst)
        where = dst.name if answers(dst, "MOVED") else "lost"
    said = dst.execute("journalctl -u ch-vmm --no-pager -o cat | tail -n 40")[1]
    dst.log(f"FORCED {src.name} -> {dst.name}: the guest is {where}; {src.name}: {sent}; {dst.name}: {got}\n{said}")
    for h in [src, dst]:
        h.execute("for u in ch-serial ch-recv ch-vmm; do systemctl stop $u || true; systemctl reset-failed $u || true; done")
        h.wait_until_fails("systemctl list-units --all --plain --no-legend 'ch-*' | grep .")
    return where, sent


for other in [noavx2, narrow, newer]:
    for src, dst in [(hostA, other), (other, hostA)]:
        where, sent = move(src, dst)
        assert where != "lost", f"{src.name} -> {dst.name}"
        # Cloud Hypervisor looks for features that are missing before it sends the memory. It does not
        # compare the size of addresses. The move fails, both ways, when the target builds the devices,
        # which are at the end of the addresses. The guest is paused by then.
        if dst == noavx2 or other == narrow:
            assert where == src.name, f"{src.name} -> {dst.name}: the guest runs on {where}"
            assert ("paused" in sent) == (other == narrow), f"{src.name} -> {dst.name}: {sent}"
