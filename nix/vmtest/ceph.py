# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The Ceph node's helper (nix/vmtest/ceph.py), prepended to the scripts of
# tests with the Ceph node (mkTest withCeph).
CEPH_OUT = "/var/lib/ceph-test"


def ceph_ready(hosts):
    """Start the VMs, wait for the cluster, give every host the admin conf
    and keyring under /etc/ceph."""
    start_all()
    ceph.wait_for_file(f"{CEPH_OUT}/ready", timeout=600)
    conf = ceph.succeed(f"cat {CEPH_OUT}/ceph.conf")
    keyring = ceph.succeed(f"cat {CEPH_OUT}/ceph.client.admin.keyring")
    for h in hosts:
        h.wait_for_unit("multi-user.target")
        put(h, "/etc/ceph/ceph.conf", conf)
        put(h, "/etc/ceph/ceph.client.admin.keyring", keyring)
        h.succeed("ceph -s >/dev/null")


def rbd_map(h, image, options=""):
    """Map image on h and return its device. rbd waits for the events of the
    kernel (noudev). Those of udev come from a udevd in rbd's own network
    namespace, and a container has none: it would wait for ever.
    Containers share the kernel, and rbd knows its device by the image's name
    only: never map one image on two hosts at the same time."""
    return h.succeed(f"timeout -v -s KILL 60 rbd device map -o noudev,noshare,ms_mode=crc {options} {image}").strip()


def rbd_unmap(h, device):
    """Unmap device on h. udev may have it open for a moment after a write."""
    h.succeed(f"timeout -v -s KILL 60 sh -c 'until rbd device unmap -o noudev {device}; do sleep 1; done'")
