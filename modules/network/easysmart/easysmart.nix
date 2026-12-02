# The rack's TL-SG1024DE, as a flake package: its VLAN table and PVIDs,
# generated from IPAM (./_config.nix), converged by ./easysmart.mjs over an ssh
# forward through greennet (./_deploy.nix).
#
#   just easysmart diff  /  just easysmart apply      (./easysmart.just)
{ inputs, ipam, ... }:
{
  flake.packages.x86_64-linux.easysmart-deploy = import ./_deploy.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
    inherit ipam;
  };
}
