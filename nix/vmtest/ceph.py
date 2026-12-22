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
