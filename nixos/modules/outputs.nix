# Expose the wrapped shell so it can be built and smoke-tested without touching
# a VM: `nix build .#nushell`.
{ inputs, ... }:
{
  # The address plan, as a flake output, so it is consumable outside this repo:
  #   nix eval .#ipam.networks.shamrock-cluster.ipv4
  # Intended consumers are the Arista config, k8s BGP/MetalLB pools, and anything
  # else that needs to agree with greennet on what lives where.
  flake.ipam = import ../ipam;

  flake.packages.x86_64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.x86_64-linux;

  flake.packages.aarch64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.aarch64-linux;
}
