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
      (import ../arista/startup-config.nix { inherit (inputs.nixpkgs) lib; });

  # Day-2 config management for the switch: converge it to the generated file
  # above, with a commit timer so a config that cuts our own path self-reverts.
  #   just arista-diff  /  just arista-apply
  flake.packages.x86_64-linux.arista-deploy = import ../arista/deploy.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
    startupConfig = inputs.self.packages.x86_64-linux.arista-startup-config;
  };

  # The same for the rack's TL-SG1024DE: its VLAN table and PVIDs, generated
  # from IPAM, reached through greennet.
  #   just easysmart-diff  /  just easysmart-apply
  flake.packages.x86_64-linux.easysmart-deploy = import ../easysmart/deploy.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };

  # Imports the official Home Assistant OS image and creates the VM on
  # greennet's incus. Runs on greennet, not here:  just ha-provision
  flake.packages.x86_64-linux.home-assistant-vm = import ../incus/home-assistant.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };

  # First-flash SD images for the NUT nodes. aarch64, and far too much to build
  # under emulation: built on the fleet's aarch64 machine by `just pi-image`.
  # After the first boot a node is updated in place with `just pi-switch`.
  flake.packages.aarch64-linux.nut-office-sd-image =
    inputs.self.nixosConfigurations.nut-office.config.system.build.sdImage;
  flake.packages.aarch64-linux.nut-rack-2200-sd-image =
    inputs.self.nixosConfigurations.nut-rack-2200.config.system.build.sdImage;
  flake.packages.aarch64-linux.nut-rack-1500-sd-image =
    inputs.self.nixosConfigurations.nut-rack-1500.config.system.build.sdImage;

  flake.packages.x86_64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.x86_64-linux;

  flake.packages.aarch64-linux.nushell =
    import ../wrappers/nushell.nix inputs
      inputs.nixpkgs.legacyPackages.aarch64-linux;

  # The sops toolchain, deliberately absent from every host: secrets are edited
  # here and only ever decrypted there.
  #   nix develop -c sops secrets/common.yaml   (or: just secrets-edit common.yaml)
  # sops looks for the operator age key at ~/.config/sops/age/keys.txt on its
  # own, so there is nothing to export.
  flake.devShells.x86_64-linux.default = inputs.nixpkgs.legacyPackages.x86_64-linux.mkShellNoCC {
    packages = with inputs.nixpkgs.legacyPackages.x86_64-linux; [
      sops
      age
      ssh-to-age
    ];
  };

  # Operator-side Kubernetes PKI: create a cluster's CAs in sops, and issue
  # admin kubeconfigs from them.  just k8s-pki-init / k8s-kubeconfig /
  # k8s-agent-kubeconfig
  flake.packages.x86_64-linux.k8s-pki = import ../kubernetes/pki-tool.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };

  # Client certificates for the mTLS in front of Home Assistant. The private
  # key stays on the workstation; only the CSR and the signed certificate are
  # ever shared.  just mtls-key / just mtls-p12
  flake.packages.x86_64-linux.mtls-client-cert = import ../mtls/client-cert.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };
}
