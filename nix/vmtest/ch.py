# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# cloud-hypervisor helpers for VM tests (nix/vmtest/ch.py).
VM = "/run/vm"


def ch_start(h):
    """Start a VMM in /run/vm as the transient unit ch-vmm."""
    h.succeed(f"mkdir -p {VM} && cd {VM} && rm -f api.sock api.sock.lock serial.sock serial.sock.lock migrate.sock events.json serial.out serial.in")
    h.succeed(f"systemd-run --unit=ch-vmm --collect -p WorkingDirectory={VM} -p KillMode=mixed "
              "cloud-hypervisor --api-socket path=api.sock --event-monitor path=events.json --guest-shutdown-action shutdown-vm")
    h.wait_until_succeeds(f"curl -sf --unix-socket {VM}/api.sock http://localhost/api/v1/vmm.ping")


def api(h, method, endpoint, body=None, check=True):
    data = f"-H 'Content-Type: application/json' -d {shlex.quote(json.dumps(body))}" if body is not None else ""
    cmd = f"curl -sS -w ' HTTP%{{http_code}}' --unix-socket {VM}/api.sock -X {method} {data} http://localhost/api/v1/{endpoint}"
    out = h.succeed(cmd)
    if check and not (out.endswith("HTTP200") or out.endswith("HTTP204")):
        raise Exception(f"{h.name}: {endpoint}: {out}")
    return out


def serial_attach(h):
    """Carry the serial socket to /run/vm/serial.out, and /run/vm/serial.in to it."""
    # A fresh serial.in, read from its start: nothing sent before is sent again,
    # and nothing sent from now on is missed.
    h.succeed(f"systemctl stop ch-serial 2>/dev/null || true; systemctl reset-failed ch-serial 2>/dev/null || true; : > {VM}/serial.in")
    h.succeed(f"systemd-run --unit=ch-serial --collect -p WorkingDirectory={VM} -p Environment=PATH=/run/current-system/sw/bin "
              f"socat UNIX-CONNECT:{VM}/serial.sock SYSTEM:'tail -c +1 -f {VM}/serial.in & cat >> {VM}/serial.out'")


def send(h, line):
    h.succeed(f"printf '%s\\n' {shlex.quote(line)} >> {VM}/serial.in")


def wait_serial(h, text, timeout=120):
    """Wait for a complete line with the text: a number at its end is all there, too."""
    try:
        h.wait_until_succeeds(f"grep -aF {shlex.quote(text)} {VM}/serial.out | grep -q \"$(printf '\\r')\"", timeout=timeout)
    except Exception:
        for c in ["ls -l /dev/kvm", f"ls -l {VM}", f"tail -c 3000 {VM}/serial.out", "systemctl status ch-vmm ch-serial --no-pager", "journalctl -u ch-vmm -u ch-serial --no-pager | tail -30", f"curl -s --unix-socket {VM}/api.sock http://localhost/api/v1/vm.info | head -c 400", "dmesg | tail -20"]:
            h.log(f"--- {c}\n" + h.execute(c + " 2>&1")[1])
        raise


def events(h):
    return h.succeed(f"grep -o '\"event\": \"[a-z-]*\"' {VM}/events.json | cut -d'\"' -f4 | tr '\\n' ' '")


def config_disk(h, user_data):
    """Build the NoCloud config disk in /run/vm/config.img, deterministically."""
    put(h, f"{VM}/ud", user_data)
    put(h, f"{VM}/md", "instance-id: m1\nlocal-hostname: m1\n")
    h.succeed(f"cd {VM} && rm -f config.img && export TZ=UTC SOURCE_DATE_EPOCH=315619200 MTOOLSRC=/dev/null MTOOLS_SKIP_CHECK=1 && "
              "mkfs.vfat -C config.img 2048 -n cidata --invariant -i 0ec70000 >/dev/null && mcopy -i config.img ud ::user-data && mcopy -i config.img md ::meta-data")


def vm_config(disks, memory=256 << 20):
    return {"payload": {"firmware": "@FIRMWARE@"}, "cpus": {"boot_vcpus": 1, "max_vcpus": 1},
            "memory": {"size": memory, "shared": True}, "disks": disks,
            "serial": {"mode": "Socket", "socket": "serial.sock"}, "console": {"mode": "Off"}}


def firmware(h):
    return h.succeed("echo -n $ECTOBASE_CH_FIRMWARE")
