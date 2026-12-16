# ectobase-ch-install-host installs the bundle once, the state directory
# 0700, and the node's own TLS files (else the shared ones).
{ runCommand, coreutils, patchelf, ectobase-ch-install-host }:
runCommand "ectobase-ch-install-host-check" {
  nativeBuildInputs = [ ectobase-ch-install-host coreutils patchelf ];
} ''
  export ECTOBASE_HOST_ROOT=$TMPDIR/opt/ectobase
  mkdir tls
  for f in ca.pem host.pem host-key.pem n1.pem n1-key.pem; do echo $f > tls/$f; done

  ectobase-ch-install-host --state-dir=$TMPDIR/state --tls-from=tls --tls-to=$TMPDIR/mig --node=n1
  ch=$(echo $ECTOBASE_HOST_ROOT/*-cloud-hypervisor-*/bin/cloud-hypervisor)
  test -x $ch
  case $(patchelf --print-interpreter $ch) in
    /opt/ectobase/*-cloud-hypervisor-*/lib/ld-linux-x86-64.so.2) ;;
    *) echo "interpreter $(patchelf --print-interpreter $ch)"; exit 1 ;;
  esac
  # Only the libraries cloud-hypervisor needs, and it runs on them (through
  # its own loader: the interpreter path is the host's /opt/ectobase).
  lib=$(dirname $(dirname $ch))/lib
  ls $lib
  test $(ls $lib | wc -l) -le 6
  $lib/ld-linux-x86-64.so.2 --library-path $lib $ch --version | grep "^cloud-hypervisor v"
  test -e $ECTOBASE_HOST_ROOT/*-OVMF-*/FV/CLOUDHV.fd
  test -x $ECTOBASE_HOST_ROOT/*-ectobase-ch-relay-*/bin/ectobase-ch-relay
  test "$(stat -c %a $TMPDIR/state)" = 700
  test "$(cat $TMPDIR/mig/host.pem)" = n1.pem
  test "$(cat $TMPDIR/mig/host-key.pem)" = n1-key.pem
  test "$(stat -c %a $TMPDIR/mig/host-key.pem)" = 600

  # A second run leaves what is installed alone, and a node without its
  # own files gets the shared ones.
  touch $(dirname $ch)/mark
  ectobase-ch-install-host --tls-from=tls --tls-to=$TMPDIR/mig2 --node=n2
  test -e $(dirname $ch)/mark
  test "$(cat $TMPDIR/mig2/host.pem)" = host.pem

  # TLS files are replaced by rename: no temporary file is left.
  echo n1-new.pem > tls/n1.pem
  ectobase-ch-install-host --tls-from=tls --tls-to=$TMPDIR/mig --node=n1
  test "$(cat $TMPDIR/mig/host.pem)" = n1-new.pem
  test "$(stat -c %a $TMPDIR/mig/host-key.pem)" = 600
  test "$(ls -A $TMPDIR/mig | sort | tr "\n" " ")" = "ca.pem host-key.pem host.pem "

  # A copy an interrupted run left is removed once it is 10 minutes old.
  mkdir $ECTOBASE_HOST_ROOT/.x-cloud-hypervisor-1.AbC123 $ECTOBASE_HOST_ROOT/.x-OVMF-1.XyZ789
  touch -d "1 hour ago" $ECTOBASE_HOST_ROOT/.x-cloud-hypervisor-1.AbC123
  ectobase-ch-install-host
  test ! -e $ECTOBASE_HOST_ROOT/.x-cloud-hypervisor-1.AbC123
  test -e $ECTOBASE_HOST_ROOT/.x-OVMF-1.XyZ789

  # Old bundle directories: one a unit runs, one a VM's firmware link names,
  # one a VM's config names, one nothing names; and a directory that is no
  # bundle's.
  r=$ECTOBASE_HOST_ROOT
  mkdir -p $r/aaaaaaaaaaaa-cloud-hypervisor-54.0/bin $r/bbbbbbbbbbbb-OVMF-1-fd/FV \
    $r/cccccccccccc-ectobase-ch-relay-old/bin $r/dddddddddddd-OVMF-0-fd/FV \
    $r/0rphan9rphan9rphan9rphan9rphan9r-cloud-hypervisor-53.0 $r/site-local
  mkdir -p units $TMPDIR/state/vm/m1
  printf "[Service]\nExecStart=$r/aaaaaaaaaaaa-cloud-hypervisor-54.0/bin/cloud-hypervisor --api-socket x\n" > units/ectobase-vm-m1.service
  ln -s $r/bbbbbbbbbbbb-OVMF-1-fd/FV/CLOUDHV.fd $TMPDIR/state/vm/m1/firmware.fd
  echo "{\"payload\":{\"firmware\":\"$r/dddddddddddd-OVMF-0-fd/FV/CLOUDHV.fd\"}}" > $TMPDIR/state/vm/m1/vm.json
  # Without --units-dir nothing is removed.
  ectobase-ch-install-host --state-dir=$TMPDIR/state
  test -e $r/cccccccccccc-ectobase-ch-relay-old
  ectobase-ch-install-host --state-dir=$TMPDIR/state --units-dir=$PWD/units
  test -e $r/aaaaaaaaaaaa-cloud-hypervisor-54.0
  test -e $r/bbbbbbbbbbbb-OVMF-1-fd
  test -e $r/dddddddddddd-OVMF-0-fd
  test ! -e $r/cccccccccccc-ectobase-ch-relay-old
  test ! -e $r/0rphan9rphan9rphan9rphan9rphan9r-cloud-hypervisor-53.0
  test -e $r/site-local
  test -x $ch
  # Once the unit is gone, its directory goes too.
  rm units/ectobase-vm-m1.service
  ectobase-ch-install-host --state-dir=$TMPDIR/state --units-dir=$PWD/units
  test ! -e $r/aaaaaaaaaaaa-cloud-hypervisor-54.0
  test -x $ch

  touch $out
''
