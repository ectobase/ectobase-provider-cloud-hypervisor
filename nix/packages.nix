# The binaries, the host bundle and the image (dockerTools). rev tags the
# image.
{ pkgs, rev }:
let
  lib = pkgs.lib;
  # Where the host bundle lives on the host, and in the chart's pods
  # (a hostPath at the same path): the VM and relay units run on the host,
  # so the paths the daemon gives them must be the host's.
  hostRoot = "/opt/ectobase";
  goModule = args: pkgs.buildGoModule ({
    version = rev;
    src = lib.cleanSource ../.;
    vendorHash = lib.fileContents ./vendor-hash;
    # One name at every revision: the modules are fetched again only when
    # go.mod or go.sum change.
    overrideModAttrs = _: { name = "ectobase-provider-cloud-hypervisor-go-modules"; };
    env.CGO_ENABLED = "0";
    ldflags = [ "-s" "-w" ];
    # make test runs the tests (KVM, systemd); the sandbox has neither.
    doCheck = false;
  } // args);
  machineruntime = goModule {
    pname = "ectobase-ch-machineruntime";
    subPackages = [ "cmd/ectobase-ch-machineruntime" ];
  };
  relay = goModule {
    pname = "ectobase-ch-relay";
    subPackages = [ "cmd/ectobase-ch-relay" ];
  };
  ch = pkgs.cloud-hypervisor;
  firmware = pkgs.OVMF-cloud-hypervisor.fd;
  # <hostRoot>/<hash>-<name> of each input (p's store name, with 12 hex
  # digits of the SHA-256 of its store path for the hash): a new version
  # lands beside the old one, which running VMs still use. Not the store
  # name itself: the bundle would refer to the store path, and the image
  # would carry its closure.
  dir = p:
    let
      path = builtins.unsafeDiscardStringContext (toString p);
      name = builtins.substring 33 (-1) (baseNameOf path);
    in
    "${hostRoot}/${builtins.substring 0 12 (builtins.hashString "sha256" path)}-${name}";
  # cloud-hypervisor with the libraries it needs (its DT_NEEDED, and
  # theirs, from its closure) and its loader in lib/, its interpreter and
  # rpath pointing there (it runs on hosts without Nix), the firmware, and
  # the static relay. Only the binary is patched (patching the libraries
  # segfaulted); the libraries' store paths (RUNPATHs, glibc's own) are
  # overwritten (remove-references-to): every library they need is loaded
  # already, by soname. The bundle refers to no store path.
  hostBundle = pkgs.runCommand "ectobase-ch-host-bundle" {
    nativeBuildInputs = [ pkgs.patchelf pkgs.removeReferencesTo ];
    closure = pkgs.closureInfo { rootPaths = [ ch relay ]; };
    allowedReferences = [ ];
  } ''
    chdir=$out${dir ch}
    mkdir -p $chdir/bin $chdir/lib
    cp ${ch}/bin/cloud-hypervisor $chdir/bin/
    chmod u+w $chdir/bin/cloud-hypervisor
    # resolve SONAME: the first closure path's lib/SONAME.
    resolve() {
      for p in $(cat $closure/store-paths); do
        if [ -e $p/lib/$1 ]; then echo $p/lib/$1; return; fi
      done
      echo "no $1 in the closure of ${ch}" >&2; exit 1
    }
    interp=$(patchelf --print-interpreter ${ch}/bin/cloud-hypervisor)
    cp -L $interp $chdir/lib/ld-linux-x86-64.so.2
    queue=$(patchelf --print-needed ${ch}/bin/cloud-hypervisor)
    while [ -n "$queue" ]; do
      set -- $queue; so=$1; shift; queue="$*"
      [ -e $chdir/lib/$so ] && continue
      src=$(resolve $so)
      cp -L $src $chdir/lib/$so
      queue="$queue $(patchelf --print-needed $src)"
    done
    chmod -R u+w $chdir
    patchelf --set-interpreter ${dir ch}/lib/ld-linux-x86-64.so.2 \
      --set-rpath ${dir ch}/lib $chdir/bin/cloud-hypervisor
    for p in $(cat $closure/store-paths); do
      find $chdir -type f -exec remove-references-to -t $p {} +
    done
    mkdir -p $out${dir firmware}/FV $out${dir relay}/bin
    cp ${firmware}/FV/CLOUDHV.fd $out${dir firmware}/FV/
    cp ${relay}/bin/ectobase-ch-relay $out${dir relay}/bin/
    # The relay is static; its store paths are Go's tzdata, mime and services
    # tables, which it does not read.
    chmod -R u+w $out
    for p in $(cat $closure/store-paths); do
      remove-references-to -t $p $out${dir relay}/bin/ectobase-ch-relay
    done
  '';
  installHost = pkgs.writeShellApplication {
    name = "ectobase-ch-install-host";
    runtimeInputs = [ pkgs.coreutils pkgs.findutils pkgs.gnugrep ];
    text = builtins.replaceStrings [ "@bundle@" ] [ "${hostBundle}${hostRoot}" ]
      (builtins.readFile ../hack/install-host.sh);
  };
in
{
  ectobase-ch-machineruntime = machineruntime;
  ectobase-ch-relay = relay;
  ectobase-ch-host-bundle = hostBundle;
  ectobase-ch-install-host = installHost;
  image-ectobase-ch-machineruntime = pkgs.dockerTools.buildLayeredImage {
    name = "ghcr.io/ectobase/ectobase-ch-machineruntime";
    tag = rev;
    contents = [ installHost ];
    config = {
      Entrypoint = [
        "${machineruntime}/bin/ectobase-ch-machineruntime"
        "--cloud-hypervisor=${dir ch}/bin/cloud-hypervisor"
        "--firmware=${dir firmware}/FV/CLOUDHV.fd"
        "--relay=${dir relay}/bin/ectobase-ch-relay"
      ];
      User = "0:0";
      # mkfs.vfat, mmd and mcopy build the config disks; the init
      # container runs ectobase-ch-install-host by name, the probes
      # ectobase-ch-machineruntime.
      # The registry shows them, and links the image to its repository.
      Labels = {
        "org.opencontainers.image.source" = "https://github.com/ectobase/ectobase-provider-cloud-hypervisor";
        "org.opencontainers.image.revision" = rev;
      };
      Env = [ "PATH=${lib.makeBinPath [ machineruntime installHost pkgs.dosfstools pkgs.mtools pkgs.coreutils ]}" ];
    };
  };
}
