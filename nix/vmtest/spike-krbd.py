# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The gating spike: live-migrate a cloud-hypervisor VM between
# hostA and hostB whose disk is the same RBD image mapped with krbd on each
# host (a block_path), each mapping as its own attachment user with
# provider-ceph's caps (mon 'allow r'), while the guest writes a counter with
# O_DIRECT and the sender's link is slowed so writes are in flight at the
# switchover. Each round asserts that the source's rbd device had a write in
# flight during the send, and that the image's exclusive lock moved from the
# source's client to the target's. After each move the guest verifies every
# block; at the end the host reads them back from the image.
hosts = [hostA, hostB]
ceph_ready(hosts)
admin = hostA
admin.succeed("rbd namespace create rbd/vol1")
admin.succeed("rbd create --size 256M rbd/vol1/disk")
features = json.loads(admin.succeed("rbd info --format json rbd/vol1/disk"))["features"]
admin.log(f"features: {features}")
assert "exclusive-lock" in features, features
admin_dev = rbd_map(admin, "rbd/vol1/disk")
admin.succeed(f"dd if=$ECTOBASE_CH_TEST_GUEST/disk.raw of={admin_dev} bs=1M oflag=direct status=none")
rbd_unmap(admin, admin_dev)
dev = {}
for h, user in [(hostA, "ecto-att-a"), (hostB, "ecto-att-b")]:
    key = new_user(admin, user, "rbd", "vol1", "disk")
    put(h, f"/etc/ceph/ceph.client.{user}.keyring", f"[client.{user}]\n\tkey = {key}\n", "0600")
    dev[h.name] = rbd_map(h, "rbd/vol1/disk", f"--id {user} --keyring /etc/ceph/ceph.client.{user}.keyring")
    h.succeed(f"mkdir -p {VM} && ln -sf {dev[h.name]} {VM}/vol-root.blk")
    config_disk(h, "#cloud-config\n# ectobase-counter\n")
    h.log(f"{h.name}: mapped {dev[h.name]} as client.{user}")

fw = firmware(hostA)
# direct: O_DIRECT on the host, past its page cache (Decision 28).
cfg = vm_config([{"id": "vol-root", "path": "vol-root.blk", "image_type": "Raw", "direct": True},
                 {"id": "config", "path": "config.img", "readonly": True, "image_type": "Raw"}])
cfg["payload"]["firmware"] = fw
ch_start(hostA)
api(hostA, "PUT", "vm.create", cfg)
serial_attach(hostA)
api(hostA, "PUT", "vm.boot")
wait_serial(hostA, "ECTOBASE-COUNTER-VERIFIED 0")
# The counter starts two programs for each write, and the disk rests meanwhile: too long with a slow
# processor. Three more writers, behind the counter's blocks, keep it busy. They move with the guest.
for block in [400001, 400002, 400003]:
    send(hostA, f"while [ ! -e /stop ]; do dd if=/dev/zero of=/dev/vda bs=512 seek={block} count=1 oflag=direct conv=notrunc 2>/dev/null; done &")
hostA.sleep(5)

ip = {h.name: h.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip() for h in hosts}
ceph_ip = ceph.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip()


def counter(h, tag):
    send(h, f"echo {tag} $(dd if=/dev/vda bs=512 skip=131072 count=1 iflag=direct 2>/dev/null | head -c 20)")
    wait_serial(h, f"{tag} next")
    return int(h.succeed(f"grep -a '{tag} next' {VM}/serial.out | tail -1 | grep -o 'next[0-9]*' | tail -1").strip()[4:])


def locker(h, when):
    """The image's one locker, which must be h's kernel client."""
    locks = json.loads(admin.succeed("rbd lock ls --format json rbd/vol1/disk"))
    assert len(locks) == 1, (when, locks)
    lock = locks[0]
    assert lock["address"].startswith(ip[h.name] + ":"), (when, h.name, ip[h.name], lock)
    return lock


src, dst = hostA, hostB
for rnd in [1, 2, 3, 4]:
    ch_start(dst)
    dst.succeed(f"systemd-run --unit=ch-recv --collect curl -sS --unix-socket {VM}/api.sock -X PUT -H 'Content-Type: application/json' "
                "-d '{\"receiver_url\":\"tcp:0.0.0.0:6000\"}' http://localhost/api/v1/vm.receive-migration")
    # Not wait_for_open_port: the VMM takes the first connection as the
    # migration, and a probe fails it.
    dst.wait_until_succeeds(f"grep -q migration-receive-ready {VM}/events.json")
    # Every write of the source to the Ceph node now takes at least 25 ms
    # more on the wire, so writes are in flight at the switchover; the
    # migration stream to the other host is not slowed.
    src.succeed("tc qdisc add dev eth1 root handle 1: prio && "
                "tc qdisc add dev eth1 parent 1:3 handle 30: netem delay 25ms && "
                f"tc filter add dev eth1 parent 1:0 protocol ip u32 match ip dst {ceph_ip}/32 flowid 1:3")
    src.sleep(2)
    # The source's kernel client has a write in flight most of the time.
    srcdev = dev[src.name].split("/")[-1]
    busy = src.succeed(f"n=0; for i in $(seq 1 100); do read r w < /sys/block/{srcdev}/inflight; [ $w -gt 0 ] && n=$((n+1)); sleep 0.01; done; echo $n").strip()
    src.log(f"round {rnd}: {src.name}'s rbd device had a write in flight in {busy} of 100 samples before the send")
    assert int(busy) >= 90, busy
    lock_before = locker(src, f"round {rnd} before")
    # Sample the source's rbd device from the send's start to its end.
    put(src, "/tmp/inflight.sh",
        f"until grep -q 'migration-started\\|migration-failed' {VM}/events.json; do sleep 0.005; done\n"
        "n=0; s=0\n"
        f"until grep -q 'migration-finished\\|migration-failed' {VM}/events.json; do\n"
        f"  read r w < /sys/block/{srcdev}/inflight; s=$((s+1)); [ $w -gt 0 ] && n=$((n+1)); sleep 0.005\n"
        "done\n"
        f"echo $n $s > /tmp/inflight-{rnd}.tmp && mv /tmp/inflight-{rnd}.tmp /tmp/inflight-{rnd}\n")
    src.succeed("systemd-run --unit=ch-inflight --collect -p Environment=PATH=/run/current-system/sw/bin sh /tmp/inflight.sh")
    api(src, "PUT", "vm.send-migration", {"destination_url": f"tcp:{ip[dst.name]}:6000"})
    src.wait_until_succeeds(f"grep -q 'migration-finished\\|migration-failed' {VM}/events.json", timeout=300)
    src.wait_for_file(f"/tmp/inflight-{rnd}", timeout=30)
    src.succeed("tc qdisc del dev eth1 root")
    inflight_n, inflight_s = (int(x) for x in src.succeed(f"cat /tmp/inflight-{rnd}").split())
    ev = events(src)
    src.log(f"round {rnd}: {src.name} -> {dst.name}: {ev}")
    assert "migration-finished" in ev, ev
    src.log(f"round {rnd}: during the send {src.name}'s rbd device had a write in flight in {inflight_n} of {inflight_s} samples")
    assert inflight_n >= 1, (inflight_n, inflight_s)
    dst.wait_until_succeeds(f"grep -q migration-receive-finished {VM}/events.json", timeout=60)
    serial_attach(dst)
    # The guest goes on writing on the target: the counter advances there,
    # which needs the exclusive lock to have moved to the target's client.
    a = counter(dst, f"ROUND-{rnd}-A")
    dst.sleep(3)
    b = counter(dst, f"ROUND-{rnd}-B")
    lock_after = locker(dst, f"round {rnd} after")
    assert lock_after["locker"] != lock_before["locker"], (lock_before, lock_after)
    # Every block written so far, read once by the guest on the target.
    send(dst, f"echo ROUND-{rnd}-V $(/ectobase-counter verify /dev/vda)")
    wait_serial(dst, f"ROUND-{rnd}-V ECTOBASE-COUNTER-", timeout=300)
    verified = dst.succeed(f"grep -a 'ROUND-{rnd}-V ECTOBASE-COUNTER-' {VM}/serial.out | tail -1 | tr -d '\\r'").strip()
    dst.log(f"round {rnd}: on {dst.name} the counter went {a} -> {b} in 3 s; lock {lock_before['locker']}@{lock_before['address']} -> "
            f"{lock_after['locker']}@{lock_after['address']}; guest: {verified}")
    assert b > a, (a, b)
    assert verified.startswith(f"ROUND-{rnd}-V ECTOBASE-COUNTER-VERIFIED "), verified
    assert int(verified.split()[-1]) >= b, (verified, b)
    src.succeed("systemctl stop ch-serial ch-vmm 2>/dev/null || true")
    src, dst = dst, src

# Stop the counter, verify every block from inside the guest, then read
# them back on the host.
send(src, "touch /stop")
wait_serial(src, "ECTOBASE-COUNTER-STOPPED")
n = int(src.succeed(f"grep -a ECTOBASE-COUNTER-STOPPED {VM}/serial.out | tail -1 | grep -o '[0-9]*' | tail -1"))
send(src, "/ectobase-counter verify /dev/vda")
# One read of every block, checked by awk in the guest.
wait_serial(src, f"ECTOBASE-COUNTER-VERIFIED {n}", timeout=600)
last = src.succeed(f"grep -a 'ECTOBASE-COUNTER-' {VM}/serial.out | tail -1 | tr -d '\\r'").strip()
assert last == f"ECTOBASE-COUNTER-VERIFIED {n}", last
assert "ECTOBASE-COUNTER-BAD" not in src.succeed(f"cat {VM}/serial.out")
# A short read counts its missing blocks as wrong; dd failing fails it all.
bad = src.succeed(f"set -o pipefail; dd if={dev[src.name]} bs=512 skip=131073 count={n} iflag=direct status=none | "
                  f"awk -v n={n} " "'{sub(/ +$/,\"\"); if ($0 != \"ctr-\" NR-1) b++} END {if (NR != n) b += (NR < n ? n - NR : NR - n); print b+0}'").strip()
src.log(f"SPIKE: the guest wrote {n} blocks across 4 migrations; {bad} wrong on the image")
assert bad == "0", bad
src.log("SPIKE PASS")
