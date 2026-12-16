# The binaries, the host bundle and the image (dockerTools). rev tags the
# image.
{ pkgs, rev }:
let
  lib = pkgs.lib;
  # Where the host bundle lives on the host, and in the DaemonSet's pods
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
  # <hostRoot>/<store name of p>: one directory per input, so a new
  # version lands beside the old one, which running VMs still use.
  dir = p: "${hostRoot}/${builtins.unsafeDiscardStringContext (baseNameOf p)}";
  # cloud-hypervisor with the libraries of its closure, its interpreter
  # and rpath pointing into its own directory (it runs on hosts without
  # Nix), the firmware, and the static relay.
  hostBundle = pkgs.runCommand "ectobase-ch-host-bundle" {
    nativeBuildInputs = [ pkgs.patchelf ];
    closure = pkgs.closureInfo { rootPaths = [ ch ]; };
  } ''
    chdir=$out${dir ch}
    mkdir -p $chdir/bin $chdir/lib
    cp ${ch}/bin/cloud-hypervisor $chdir/bin/
    for p in $(cat $closure/store-paths); do
      if [ -d $p/lib ]; then
        find $p/lib -maxdepth 1 \( -name '*.so' -o -name '*.so.*' \) -exec cp -Ln {} $chdir/lib/ \;
      fi
    done
    chmod -R u+w $chdir
    patchelf --set-interpreter ${dir ch}/lib/ld-linux-x86-64.so.2 \
      --set-rpath ${dir ch}/lib $chdir/bin/cloud-hypervisor
    mkdir -p $out${dir firmware}/FV $out${dir relay}/bin
    cp ${firmware}/FV/CLOUDHV.fd $out${dir firmware}/FV/
    cp ${relay}/bin/ectobase-ch-relay $out${dir relay}/bin/
  '';
  installHost = pkgs.writeShellApplication {
    name = "ectobase-ch-install-host";
    runtimeInputs = [ pkgs.coreutils ];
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
      # container runs ectobase-ch-install-host by name.
      Env = [ "PATH=${lib.makeBinPath [ installHost pkgs.dosfstools pkgs.mtools pkgs.coreutils ]}" ];
    };
  };
}
