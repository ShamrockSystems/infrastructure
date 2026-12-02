# Imports the official Home Assistant OS image and creates the VM on greennet's
# incus (./_incus-provision.nix). Runs on greennet, not here:  just ha-provision
{ inputs, ipam, ... }:
{
  flake.packages.x86_64-linux.home-assistant-vm = import ./_incus-provision.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
    inherit ipam;
  };
}
