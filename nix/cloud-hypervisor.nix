# Cloud Hypervisor of nixpkgs with our patches. flake.nix puts it in the place of nixpkgs' own:
# the host bundle ships it, and every test runs it. A new version that a patch does not fit fails to build.
{ cloud-hypervisor }:
cloud-hypervisor.overrideAttrs (old: {
  patches = (old.patches or [ ]) ++ [ ./patches/cloud-hypervisor-lock-order.patch ];
  # nixpkgs' tests leave out the crate that we patch, as it needs /dev/kvm.
  doCheck = false;
})
