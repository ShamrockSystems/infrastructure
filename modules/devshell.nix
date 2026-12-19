# The operator toolchain, deliberately absent from every host: secrets are
# edited here and only ever decrypted there.
#   nix develop -c sops secrets/common.yaml   (or: just secrets-edit common.yaml)
# sops looks for the operator age key at ~/.config/sops/age/keys.txt on its
# own, so there is nothing to export.
#
# `just` is here too: the justfile uses modules (`mod`), so it needs a just
# that has them (1.31 or later), and this pins one.
{ inputs, ... }:
{
  flake.devShells.x86_64-linux.default = inputs.nixpkgs.legacyPackages.x86_64-linux.mkShellNoCC {
    packages = with inputs.nixpkgs.legacyPackages.x86_64-linux; [
      sops
      age
      ssh-to-age
      just
      # VM consoles, image uploads and migrations on the clusters
      # (./kubernetes/virtctl.nix)
      inputs.self.packages.x86_64-linux.virtctl
    ];
  };

  # Projects work (Go, the web UI, PostgreSQL for its tests):
  #   nix develop .#projects   (herdr has these on its PATH already)
  flake.devShells.x86_64-linux.projects = inputs.nixpkgs.legacyPackages.x86_64-linux.mkShellNoCC {
    packages = [
      (import ./kubernetes/apps/_projects/toolchain.nix inputs.nixpkgs.legacyPackages.x86_64-linux)
      inputs.nixpkgs.legacyPackages.x86_64-linux.just
    ];
  };
}
