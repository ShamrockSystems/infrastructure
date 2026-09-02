# Expose the wrapped shell so it can be built and smoke-tested without touching
# a VM: `nix build .#nushell`.
{ inputs, ... }:
{
  flake.packages.x86_64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.x86_64-linux;

  flake.packages.aarch64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.aarch64-linux;
}
