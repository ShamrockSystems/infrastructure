# virtctl, KubeVirt's client, at the version the cluster runs
# (./apps/kubevirt.nix): VM consoles, `virtctl ssh` / `port-forward` through
# the API server, image uploads to CDI, migrations. nixpkgs has 1.8.4, two
# minor releases behind the server; this is its derivation at 1.10.0 (the
# repository vendors its modules, so there is no vendorHash to update).
# Bump it with the server.
#
# On herdr (../aspects/services/herdr/_guest.nix) and in the devshell
# (../devshell.nix).
{ inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  version = "1.10.0";
in
{
  flake.packages.x86_64-linux.virtctl = pkgs.kubevirt.overrideAttrs (_: {
    inherit version;
    src = pkgs.fetchFromGitHub {
      owner = "kubevirt";
      repo = "kubevirt";
      tag = "v${version}";
      hash = "sha256-u751R3855L2A3kLXryRmh1gg+oh2gFYwpBfOLh1Vtcs=";
    };
    ldflags = [
      "-X kubevirt.io/client-go/version.gitCommit=v${version}"
      "-X kubevirt.io/client-go/version.gitTreeState=clean"
      "-X kubevirt.io/client-go/version.gitVersion=v${version}"
    ];
    passthru = { };
  });
}
