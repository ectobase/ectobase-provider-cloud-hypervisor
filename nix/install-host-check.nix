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

  touch $out
''
