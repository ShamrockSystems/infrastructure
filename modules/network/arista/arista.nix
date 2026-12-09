# The Arista 7050TX, as flake packages. Its config is generated from IPAM
# (./_startup-config.nix), delivered once by ZTP (modules/aspects/router/ztp.nix
# serves the same file), and converged after that by ./_deploy.nix.
#
#   nix build .#arista-startup-config && cat result
#   just arista diff  /  just arista apply      (./arista.just)
{
  inputs,
  ipam,
  keys,
  ...
}:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
in
{
  # Buildable and readable without touching a switch. This is the same file ZTP
  # serves, so it doubles as the console-paste fallback if ZTP does not engage.
  flake.packages.x86_64-linux.arista-startup-config = pkgs.writeText "arista-startup-config" (
    import ./_startup-config.nix {
      inherit (inputs.nixpkgs) lib;
      inherit ipam keys;
    }
  );

  # Day-2 config management for the switch: converge it to the generated file
  # above, with a commit timer so a config that cuts our own path self-reverts.
  flake.packages.x86_64-linux.arista-deploy = import ./_deploy.nix {
    inherit pkgs ipam keys;
    startupConfig = inputs.self.packages.x86_64-linux.arista-startup-config;
  };
}
