# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The integration tests' guest: a UEFI-bootable raw disk (GPT, one ESP with a
# unified kernel image) whose initramfs init reports on the serial port:
#   ECTOBASE-GUEST-UP                  the init started
#   ECTOBASE-USERDATA <sha256>         the config disk's user data (cidata or config-2)
#   ECTOBASE-USERDATA-NONE             no config disk
#   ECTOBASE-PWRBTN <event>            the ACPI power button is armed
#   ECTOBASE-POWEROFF                  the power button was pressed
# and leaves a shell on ttyS0. User data containing the word
# "ectobase-counter" starts the counter workload on /dev/vda (see
# ectobase-counter). With "ectobase-echo" the guest sends back each byte it gets
# on ttyS0, instead of a shell. The disk is 128 MiB: the ESP fills 1..63 MiB, and the
# counter area starts at 64 MiB.
{ runCommand, linuxPackages, makeModulesClosure, makeInitrd, pkgsStatic, go, writeScript, systemdUkify, util-linux, mtools, dosfstools }:
let
  kernel = linuxPackages.kernel;
  modules = makeModulesClosure {
    kernel = kernel.modules;
    firmware = kernel.modules;
    allowMissing = true;
    rootModules = [ "virtio_pci" "virtio_blk" "virtio_net" "vfat" "nls_cp437" "nls_iso8859_1" "button" "evdev" ];
  };
  busybox = pkgsStatic.busybox;
  # Programs that a test starts from the console.
  program = name: src: runCommand name { nativeBuildInputs = [ go ]; } ''
    export HOME=$TMPDIR GOCACHE=$TMPDIR/cache GO111MODULE=off CGO_ENABLED=0
    go build -trimpath -ldflags="-s -w" -o $out ${src}
  '';
  # The disk load of the durable-writes test.
  io = program "ectobase-io" ../test/guestio/main.go;
  # Moves the addresses of its PCI devices all the time (TestMoveWhileABarMoves in pkg/chapi).
  bars = program "ectobase-bars" ../test/guestbars/main.go;
  # ectobase-counter run|verify DEV: block 131072 (64 MiB) holds "next <n>";
  # blocks 131073+i hold "ctr-<i>". run verifies, then appends until /stop
  # exists; verify checks blocks 0..n-1 and prints the result.
  counter = writeScript "ectobase-counter" ''
    #!/bin/sh
    dev=$2; base=131072
    next() { v=$(dd if=$dev bs=512 skip=$base count=1 iflag=direct 2>/dev/null | head -c 20 | tr -d ' \0'); case "$v" in next*) echo "''${v#next}";; *) echo 0;; esac; }
    # One read of all n blocks (512-byte lines: "ctr-<i>", padded, "\n").
    verify() {
      n=$(next)
      bad=$(dd if=$dev bs=512 skip=$((base + 1)) count=$n iflag=direct 2>/dev/null |
        awk -v n=$n '{ sub(/ +$/, ""); if ($0 != "ctr-" NR-1) { print NR-1 " [" $0 "]"; exit } } END { if (NR < n) print NR " [missing]" }' | head -1)
      if [ -n "$bad" ]; then echo "ECTOBASE-COUNTER-BAD $bad"; return 1; fi
      echo "ECTOBASE-COUNTER-VERIFIED $n"
    }
    case $1 in
      verify) verify ;;
      run)
        verify || exit 1
        i=$(next)
        while [ ! -e /stop ]; do
          printf '%-511s\n' "ctr-$i" | dd of=$dev bs=512 seek=$((base + 1 + i)) count=1 oflag=direct conv=notrunc 2>/dev/null
          i=$((i + 1))
          printf '%-511s\n' "next$i" | dd of=$dev bs=512 seek=$base count=1 oflag=direct conv=notrunc 2>/dev/null
        done
        echo "ECTOBASE-COUNTER-STOPPED $i" ;;
    esac
  '';
  init = writeScript "init" ''
    #!/bin/sh
    export PATH=/bin
    mount -t proc proc /proc
    mount -t sysfs sys /sys
    mount -t devtmpfs dev /dev
    mkdir -p /tmp /cfg
    for m in virtio_pci virtio_blk virtio_net vfat nls_cp437 nls_iso8859_1 button evdev; do modprobe $m; done
    exec >/dev/ttyS0 2>&1 </dev/ttyS0
    echo ECTOBASE-GUEST-UP
    dev=$(findfs LABEL=cidata 2>/dev/null || findfs LABEL=config-2 2>/dev/null)
    if [ -n "$dev" ] && mount -o ro -t vfat "$dev" /cfg; then
      f=/cfg/user-data; [ -f "$f" ] || f=/cfg/openstack/latest/user_data
      echo "ECTOBASE-USERDATA $(sha256sum "$f" | cut -d' ' -f1)"
      if grep -q ectobase-counter "$f"; then /ectobase-counter run /dev/vda & fi
      if grep -q ectobase-echo "$f"; then echo=1; fi
      umount /cfg
    else
      echo ECTOBASE-USERDATA-NONE
    fi
    for e in /sys/class/input/input*; do
      if grep -q 'Power Button' "$e/name" 2>/dev/null; then
        ev=$(ls "$e" | grep '^event' | head -1)
        echo "ECTOBASE-PWRBTN $ev"
        (dd if=/dev/input/$ev of=/dev/null bs=24 count=1 2>/dev/null && { touch /stop; sleep 1; echo ECTOBASE-POWEROFF; poweroff -f; }) &
      fi
    done
    if [ -n "$echo" ]; then stty raw -echo; cat; fi
    while :; do sh; done
  '';
  initrd = makeInitrd {
    contents = [
      { object = init; symlink = "/init"; }
      { object = "${busybox}/bin"; symlink = "/bin"; }
      { object = "${modules}/lib"; symlink = "/lib"; }
      { object = counter; symlink = "/ectobase-counter"; }
      { object = io; symlink = "/ectobase-io"; }
      { object = bars; symlink = "/ectobase-bars"; }
    ];
  };
in
runCommand "ectobase-test-guest" { nativeBuildInputs = [ systemdUkify util-linux mtools dosfstools ]; } ''
  ukify build --linux=${kernel}/bzImage --initrd=${initrd}/initrd \
    --cmdline="console=ttyS0 quiet" --os-release="NAME=ectobase-test-guest" --output=uki.efi
  truncate -s 128M disk.raw
  echo 'label: gpt
  start=1MiB, size=62MiB, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name=ESP' | sfdisk disk.raw
  mkfs.vfat -C esp.img $(( 62 * 1024 ))
  mmd -i esp.img ::/EFI ::/EFI/BOOT
  mcopy -i esp.img uki.efi ::/EFI/BOOT/BOOTX64.EFI
  dd if=esp.img of=disk.raw bs=1M seek=1 conv=notrunc
  mkdir -p $out
  cp disk.raw $out/disk.raw
''
