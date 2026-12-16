# The rack's TL-SG1024DE, as flake packages: its VLAN table and PVIDs,
# generated from IPAM (./_config.nix), converged by ./easysmart.mjs over an ssh
# forward through greennet (./_deploy.nix).
#
#   nix build .#easysmart-config && cat result
#   just easysmart diff  /  just easysmart apply      (./easysmart.just)
#
# easysmart-engine is the engine alone, with the generated config baked in:
# EASYSMART_URL and EASYSMART_PASSWORD come from whoever runs it
# (easysmart-deploy on the workstation; CI's deploy-easysmart, ../../ci/effects.nix).
{
  config,
  inputs,
  ipam,
  ...
}:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
in
{
  # Pretty-printed JSON so PR diffs (modules/ci/deploy-plan.nix) read cleanly.
  flake.packages.x86_64-linux.easysmart-config =
    pkgs.runCommand "easysmart-config.json"
      {
        nativeBuildInputs = [ pkgs.jq ];
        json = builtins.toJSON (import ./_config.nix { inherit ipam; });
        passAsFile = [ "json" ];
      }
      ''
        jq . "$jsonPath" >"$out"
      '';

  flake.packages.x86_64-linux.easysmart-engine = pkgs.writeShellApplication {
    name = "easysmart-engine";
    runtimeInputs = [ pkgs.nodejs ];
    text = ''
      export EASYSMART_EXPECTED="''${EASYSMART_EXPECTED:-${config.flake.packages.x86_64-linux.easysmart-config}}"
      exec node ${./easysmart.mjs} "$@"
    '';
  };

  flake.packages.x86_64-linux.easysmart-deploy = import ./_deploy.nix {
    inherit pkgs ipam;
    expected = config.flake.packages.x86_64-linux.easysmart-config;
  };
}
