# Expose the wrapped shell so it can be built and smoke-tested without touching
# a VM: `nix build .#nushell`.
{ inputs, ... }:
{
  # The address plan, as a flake output, so it is consumable outside this repo:
  #   nix eval .#ipam.networks.shamrock-cluster.ipv4
  # Intended consumers are the Arista config, k8s BGP/MetalLB pools, and anything
  # else that needs to agree with greennet on what lives where.
  flake.ipam = import ../ipam;

  # The Arista's startup-config, buildable and readable without touching a
  # switch:  nix build .#arista-startup-config && cat result
  # This is the same file ZTP serves, so it doubles as the console-paste
  # fallback if ZTP does not engage.
  flake.packages.x86_64-linux.arista-startup-config =
    inputs.nixpkgs.legacyPackages.x86_64-linux.writeText "arista-startup-config"
      (import ../arista/startup-config.nix { });

  # Day-2 config management for the switch: converge it to the generated file
  # above, with a commit timer so a config that cuts our own path self-reverts.
  #   just arista-diff  /  just arista-apply
  flake.packages.x86_64-linux.arista-deploy = import ../arista/deploy.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
    startupConfig = inputs.self.packages.x86_64-linux.arista-startup-config;
  };

  # Imports the official Home Assistant OS image and creates the VM on
  # greennet's incus. Runs on greennet, not here:  just ha-provision
  flake.packages.x86_64-linux.home-assistant-vm = import ../incus/home-assistant.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };

  flake.packages.x86_64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.x86_64-linux;

  flake.packages.aarch64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.aarch64-linux;
}
