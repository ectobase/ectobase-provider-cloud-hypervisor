# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The gating spike (plan Task 2): live-migrate a cloud-hypervisor VM between
# hostA and hostB whose disk is the same RBD image mapped with krbd on each
# host (a block_path), each mapping as its own attachment user with
# provider-ceph's caps (mon 'allow r'), while the guest writes a counter with
# O_DIRECT and the sender's link is slowed so writes are in flight at the
# switchover. After each move the guest verifies every block; at the end the
# host reads them back from the image.
hosts = [hostA, hostB]
ceph_ready(hosts)
admin = hostA
admin.succeed("rbd namespace create rbd/vol1")
admin.succeed("rbd create --size 256M rbd/vol1/disk")
admin.log(admin.succeed("rbd info rbd/vol1/disk | grep features"))
admin.succeed("rbd map -o noshare,ms_mode=crc rbd/vol1/disk >/tmp/admin-dev && "
              "dd if=$ECTOBASE_CH_TEST_GUEST/disk.raw of=$(cat /tmp/admin-dev) bs=1M oflag=direct status=none && rbd unmap $(cat /tmp/admin-dev)")
dev = {}
for h, user in [(hostA, "ecto-att-a"), (hostB, "ecto-att-b")]:
    key = new_user(admin, user, "rbd", "vol1", "disk")
    put(h, f"/etc/ceph/ceph.client.{user}.keyring", f"[client.{user}]\n\tkey = {key}\n", "0600")
    dev[h.name] = h.succeed(f"rbd device map -o noshare,ms_mode=crc --id {user} --keyring /etc/ceph/ceph.client.{user}.keyring rbd/vol1/disk").strip()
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
hostA.sleep(5)

ip = {h.name: h.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip() for h in hosts}
ceph_ip = ceph.succeed("ip -4 -o addr show eth1 | awk '{print $4}' | cut -d/ -f1").strip()

def counter(h, tag):
    send(h, f"echo {tag} $(dd if=/dev/vda bs=512 skip=131072 count=1 iflag=direct 2>/dev/null | head -c 20)")
    wait_serial(h, f"{tag} next")
    return int(h.succeed(f"grep -a '{tag} next' {VM}/serial.out | tail -1 | grep -o 'next[0-9]*' | tail -1").strip()[4:])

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
    lock_before = admin.succeed("rbd lock ls --format json rbd/vol1/disk")
    api(src, "PUT", "vm.send-migration", {"destination_url": f"tcp:{ip[dst.name]}:6000"})
    src.wait_until_succeeds(f"grep -q 'migration-finished\\|migration-failed' {VM}/events.json", timeout=300)
    src.succeed("tc qdisc del dev eth1 root")
    ev = events(src)
    src.log(f"round {rnd}: {src.name} -> {dst.name}: {ev}")
    assert "migration-finished" in ev, ev
    dst.wait_until_succeeds(f"grep -q migration-receive-finished {VM}/events.json", timeout=60)
    serial_attach(dst)
    # The guest goes on writing on the target: the counter advances there,
    # which needs the exclusive lock to have moved to the target's client.
    a = counter(dst, f"ROUND-{rnd}-A")
    dst.sleep(3)
    b = counter(dst, f"ROUND-{rnd}-B")
    inflight = dst.succeed(f"cat /sys/block/{dev[dst.name].split('/')[-1]}/inflight").strip()
    lock_after = admin.succeed("rbd lock ls --format json rbd/vol1/disk")
    dst.log(f"round {rnd}: on {dst.name} the counter went {a} -> {b} in 3 s; host inflight {inflight}; lock before {lock_before.strip()} after {lock_after.strip()}")
    assert b > a, (a, b)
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
assert "ECTOBASE-COUNTER-BAD" not in src.succeed(f"cat {VM}/serial.out")
bad = src.succeed(f"dd if={dev[src.name]} bs=512 skip=131073 count={n} iflag=direct status=none | "
                  "awk '{sub(/ +$/,\"\"); if ($0 != \"ctr-\" NR-1) b++} END {print b+0}'").strip()
src.log(f"SPIKE: the guest wrote {n} blocks across 4 migrations; {bad} wrong on the image")
assert bad == "0", bad
src.log("SPIKE PASS")
