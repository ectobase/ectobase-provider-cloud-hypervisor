# ectobase-ch-install-host: the DaemonSet's init container. It copies each
# directory of the host bundle that the host root lacks, once and by
# rename (running VMs keep the one they started with), creates
# --state-dir (mode 0700), and installs the migration TLS files from
# --tls-from (the Secret) into --tls-to: ca.pem, and <node>.pem with
# <node>-key.pem when the Secret has them for --node, else host.pem with
# host-key.pem. The host root is /opt/ectobase, where the bundle's
# binaries expect it; ECTOBASE_HOST_ROOT moves it for tests only.
root=${ECTOBASE_HOST_ROOT:-/opt/ectobase}
bundle=@bundle@
state="" tlsfrom="" tlsto="" node=""
for arg in "$@"; do
  case $arg in
    --state-dir=*) state=${arg#*=} ;;
    --tls-from=*) tlsfrom=${arg#*=} ;;
    --tls-to=*) tlsto=${arg#*=} ;;
    --node=*) node=${arg#*=} ;;
    *) echo "ectobase-ch-install-host: unknown argument $arg" >&2; exit 2 ;;
  esac
done

install -d -m 0755 "$root"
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
  install -m 0644 "$tlsfrom/ca.pem" "$tlsto/ca.pem"
  install -m 0644 "$cert" "$tlsto/host.pem"
  install -m 0600 "$key" "$tlsto/host-key.pem"
fi
