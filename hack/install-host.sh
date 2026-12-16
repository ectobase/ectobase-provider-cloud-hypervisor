# ectobase-ch-install-host: the DaemonSet's init container. It copies each
# directory of the host bundle that the host root lacks, once and by
# rename (running VMs keep the one they started with), creates
# --state-dir (mode 0700), and installs the migration TLS files from
# --tls-from (the Secret) into --tls-to: ca.pem, and <node>.pem with
# <node>-key.pem when the Secret has them for --node, else host.pem with
# host-key.pem, each by rename. The host root is /opt/ectobase, where the
# bundle's binaries expect it; ECTOBASE_HOST_ROOT moves it for tests only.
#
# It removes what earlier runs left in the host root:
# - a copy an interrupted run left (.<name>.XXXXXX), once it is 10 minutes
#   old (a concurrent run's copy is younger);
# - with --units-dir (the host's /run/systemd/transient, where systemd
#   writes each transient unit's ExecStart=), an earlier bundle's
#   directory (<hash>-<name>: 12 hex digits, or a 32-character store hash)
#   that is not this bundle's and that nothing names: no transient unit
#   file, and, under --state-dir's vm/, no symlink's target and no .json
#   file. Unit files are written before the unit starts, and a VM's
#   firmware link and config name what it boots, so a directory in use is
#   kept. Other directories in the host root are left alone.
root=${ECTOBASE_HOST_ROOT:-/opt/ectobase}
bundle=@bundle@
state="" tlsfrom="" tlsto="" node="" units=""
for arg in "$@"; do
  case $arg in
    --state-dir=*) state=${arg#*=} ;;
    --tls-from=*) tlsfrom=${arg#*=} ;;
    --tls-to=*) tlsto=${arg#*=} ;;
    --node=*) node=${arg#*=} ;;
    --units-dir=*) units=${arg#*=} ;;
    *) echo "ectobase-ch-install-host: unknown argument $arg" >&2; exit 2 ;;
  esac
done

install -d -m 0755 "$root"

find "$root" -mindepth 1 -maxdepth 1 -type d -name '.*.??????' -mmin +10 -print0 |
  while IFS= read -r -d '' d; do
    rm -rf -- "$d"
    echo "removed the interrupted copy $d"
  done

for d in "$bundle"/*; do
  name=$(basename "$d")
  [ -e "$root/$name" ] && continue
  tmp=$(mktemp -d "$root/.$name.XXXXXX")
  cp -R "$d/." "$tmp/"
  chmod -R u=rwX,go=rX "$tmp"
  mv -T "$tmp" "$root/$name"
  echo "installed $root/$name"
done

if [ -n "$state" ]; then
  install -d -m 0700 "$state"
  chmod 0700 "$state"
fi

# named DIR: whether a transient unit, or a VM directory's symlink or
# .json file, names DIR.
named() {
  if [ -d "$units" ] && grep -rqsF -- "$1/" "$units"; then
    return 0
  fi
  [ -n "$state" ] && [ -d "$state/vm" ] || return 1
  if find "$state/vm" -mindepth 2 -maxdepth 2 -type l -printf '%l\n' | grep -qF -- "$1/"; then
    return 0
  fi
  find "$state/vm" -mindepth 2 -maxdepth 2 -type f -name '*.json' -print0 |
    xargs -0 -r grep -qsF -- "$1/"
}

if [ -n "$units" ]; then
  find "$root" -mindepth 1 -maxdepth 1 -type d -regextype posix-extended \
    -regex '.*/([0-9a-f]{12}|[0-9a-df-np-sv-z]{32})-[^/]+' -print0 |
    while IFS= read -r -d '' d; do
      name=$(basename "$d")
      [ -e "$bundle/$name" ] && continue
      named "$d" && continue
      rm -rf -- "$d"
      echo "removed the unused $d"
    done
fi

# put SRC DST MODE: installs SRC at DST by rename, so that DST is never
# partly written.
put() {
  tmp=$(mktemp "$(dirname "$2")/.$(basename "$2").XXXXXX")
  install -m "$3" "$1" "$tmp"
  mv -f "$tmp" "$2"
}

if [ -n "$tlsfrom" ]; then
  if [ -z "$tlsto" ]; then
    echo "ectobase-ch-install-host: --tls-from needs --tls-to" >&2
    exit 2
  fi
  cert=$tlsfrom/host.pem key=$tlsfrom/host-key.pem
  if [ -n "$node" ] && [ -e "$tlsfrom/$node.pem" ]; then
    cert=$tlsfrom/$node.pem key=$tlsfrom/$node-key.pem
  fi
  install -d -m 0700 "$tlsto"
  put "$tlsfrom/ca.pem" "$tlsto/ca.pem" 0644
  put "$cert" "$tlsto/host.pem" 0644
  put "$key" "$tlsto/host-key.pem" 0600
fi
