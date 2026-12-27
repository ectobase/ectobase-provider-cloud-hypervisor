#!/usr/bin/env bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The gating spike: live-migrate a cloud-hypervisor VM whose data
# disk is a vhost-user-blk export of qemu-storage-daemon, between two VMMs
# on this host, while the guest writes a sequential counter to that disk
# with O_DIRECT. Each VMM has its own daemon exporting the same file, as
# each host stages its own. The data disk is throttled (200 IOPS) so that a
# request is in flight at the switchover.
#
# PASS: after every migration the guest's disk has no request in flight
# for good, and every counter block it wrote is on the file.
# FAIL: a request stays in flight (the guest's I/O hangs) or a block is
# missing.
#
# Run from the repository root in the dev shell: hack/spike/vhost-user-blk-migration.sh
# Needs /dev/kvm, $ECTOBASE_CH_BINARY, $ECTOBASE_CH_FIRMWARE, $ECTOBASE_CH_TEST_GUEST,
# qemu-storage-daemon, curl and socat on PATH. Leaves nothing running.
set -euo pipefail

ROUNDS=${ROUNDS:-8}
# IOPS throttles the data disk; 0 does not (the loss then needs luck to show).
IOPS=${IOPS:-200}
CH=$ECTOBASE_CH_BINARY
FW=$ECTOBASE_CH_FIRMWARE
GUEST=$ECTOBASE_CH_TEST_GUEST/disk.raw
# A short directory: the VMMs bind their sockets by relative path, but curl
# and socat need absolute ones under 108 bytes.
R=$(mktemp -d /tmp/spike-XXXXXX)
PIDS=()
cleanup() {
	for p in "${PIDS[@]}"; do kill -9 "$p" 2>/dev/null || true; done
	pkill -f "tail -f $R/" 2>/dev/null || true
	rm -rf "$R"
}
trap cleanup EXIT

api() { # api SOCK METHOD ENDPOINT [JSON]
	if [ $# -gt 3 ]; then
		curl -sS --unix-socket "$1" -X "$2" -H 'Content-Type: application/json' -d "$4" "http://localhost/api/v1/$3"
	else
		curl -sS --unix-socket "$1" -X "$2" "http://localhost/api/v1/$3"
	fi
}
# serial DIR: carry DIR/serial.sock to DIR/serial.out, and DIR/serial.in to it
serial() {
	: >"$1/serial.in"
	socat UNIX-CONNECT:"$1/serial.sock" SYSTEM:"tail -f $1/serial.in & cat >> $1/serial.out" >/dev/null 2>&1 &
	PIDS+=($!)
}
send() { printf '%s\n' "$2" >>"$1/serial.in"; }
waitfor() { # waitfor FILE TEXT SECONDS
	for _ in $(seq 1 $(($3 * 10))); do grep -aq "$2" "$1" 2>/dev/null && return 0; sleep 0.1; done
	echo "timed out waiting for '$2' in $1" >&2
	return 1
}
vmm() { # vmm DIR: start a VMM in DIR
	(cd "$1" && exec "$CH" --api-socket path=api.sock --event-monitor path=events.json --guest-shutdown-action shutdown-vm >ch.log 2>&1) &
	PIDS+=($!)
	echo $! >"$1/pid"
	for _ in $(seq 1 50); do [ -S "$1/api.sock" ] && return 0; sleep 0.1; done
	return 1
}

mkdir -p "$R"/{A,B}
truncate -s 256M "$R/data.raw"
for side in A B; do
	cp "$GUEST" "$R/$side/boot.raw"
	chmod u+w "$R/$side/boot.raw"
	# shellcheck disable=SC2054 # one argument with commas
	throttle=(--blockdev driver=raw,file=f,node-name=data)
	if [ "$IOPS" != 0 ]; then
		# shellcheck disable=SC2054 # the same
		throttle=(--object throttle-group,id=tg,x-iops-total="$IOPS" --blockdev driver=raw,file=f,node-name=r
			--blockdev driver=throttle,throttle-group=tg,file=r,node-name=data)
	fi
	(cd "$R/$side" && exec qemu-storage-daemon \
		--blockdev driver=file,filename="$R/data.raw",node-name=f,locking=off,cache.direct=on \
		"${throttle[@]}" \
		--export type=vhost-user-blk,id=e,node-name=data,addr.type=unix,addr.path=qsd.sock,writable=on >qsd.log 2>&1) &
	PIDS+=($!)
	ln -s qsd.sock "$R/$side/vol-data.sock"
done
sleep 1

config='{"payload":{"firmware":"'$FW'"},"cpus":{"boot_vcpus":1,"max_vcpus":1},"memory":{"size":268435456,"shared":true},"disks":[{"id":"vol-boot","path":"boot.raw","image_type":"Raw"},{"id":"vol-data","vhost_user":true,"vhost_socket":"vol-data.sock"}],"serial":{"mode":"Socket","socket":"serial.sock"},"console":{"mode":"Off"}}'
vmm "$R/A"
api "$R/A/api.sock" PUT vm.create "$config"
serial "$R/A"
api "$R/A/api.sock" PUT vm.boot
waitfor "$R/A/serial.out" ECTOBASE-PWRBTN 60
# shellcheck disable=SC2016 # the guest's shell expands it
send "$R/A" 'w() { i=0; while [ ! -e /stop ]; do printf "%-511s\n" "blk-$i" | dd of=/dev/vdb bs=512 seek=$i count=1 oflag=direct conv=notrunc 2>/dev/null; i=$((i+1)); done; echo "WROTE $i"; }; w &'
sleep 3

src=A dst=B verdict=PASS
for round in $(seq 1 "$ROUNDS"); do
	rm -f "$R/$dst"/{api.sock,api.sock.lock,serial.sock,serial.sock.lock,migrate.sock,events.json,serial.out}
	vmm "$R/$dst"
	api "$R/$dst/api.sock" PUT vm.receive-migration '{"receiver_url":"unix:migrate.sock"}' >/dev/null &
	for _ in $(seq 1 50); do [ -S "$R/$dst/migrate.sock" ] && break; sleep 0.1; done
	api "$R/$src/api.sock" PUT vm.send-migration '{"destination_url":"unix:'"$R/$dst/migrate.sock"'"}'
	waitfor "$R/$src/events.json" 'migration-finished\|migration-failed' 30
	if grep -q migration-failed "$R/$src/events.json"; then echo "round $round: the migration failed"; exit 2; fi
	serial "$R/$dst"
	sleep 2
	# A request in flight for 5 s at 200 IOPS is lost.
	stuck=yes
	for n in 1 2 3 4 5; do
		send "$R/$dst" "echo INFLIGHT-$round-$n \$(cat /sys/block/vdb/inflight)"
		sleep 1
		if grep -aq "INFLIGHT-$round-$n *0 *0" "$R/$dst/serial.out"; then stuck=no; break; fi
	done
	echo "round $round $src->$dst: migrated; $(grep -a "INFLIGHT-$round-" "$R/$dst/serial.out" | tail -1 | tr -d '\r')"
	if [ $stuck = yes ]; then verdict="FAIL: a request stayed in flight after round $round"; break; fi
	t=$src src=$dst dst=$t
done

if [ "$verdict" = PASS ]; then
	send "$R/$src" 'touch /stop'
	waitfor "$R/$src/serial.out" 'WROTE ' 30
	n=$(grep -a 'WROTE ' "$R/$src/serial.out" | tail -1 | tr -dc '0-9')
	bad=$(dd if="$R/data.raw" bs=512 count="$n" status=none | awk -v n="$n" '{sub(/ +$/,""); if ($0 != "blk-" NR-1) b++} END {if (NR != n) b += (NR < n ? n - NR : NR - n); print b+0}')
	[ "$bad" = 0 ] || verdict="FAIL: $bad of $n counter blocks are wrong"
	echo "the guest wrote $n blocks; $bad wrong"
fi
echo "SPIKE $verdict"
[ "$verdict" = PASS ]
