# The switch deploys' driver (./_switch-ci.py): deploy-easysmart and
# deploy-arista in ./effects.nix, phase 5 of ~/plans/iac-deploys.md and its
# Arista follow-up. Each switch's credential exists in CI only after the
# operator approves the deploy in grants (`switch-deploy/<switch>`,
# ../kubernetes/apps/grants.nix), and only for one use:
#
#   easysmart  the approval token reads kv/switches/easysmart (the web UI's
#              one password). The operator put it there once, from hawthorn:
#                bao kv put kv/switches/easysmart admin-password=...
#              (secrets/easysmart.yaml stays for `just easysmart apply`).
#   arista     the approval token signs a 10-minute SSH certificate for the
#              principal `arista-approved` (./deploy-ca.nix), which the switch
#              maps to its user `nixbot`. No key is stored anywhere.
{ inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  inherit (inputs.nixpkgs) lib;
in
{
  flake.packages.x86_64-linux.switch-ci =
    let
      scripts = lib.fileset.toSource {
        root = ./.;
        fileset = lib.fileset.unions [
          ./_ci_common.py
          ./_switch-ci.py
        ];
      };
    in
    pkgs.writeShellApplication {
      name = "switch-ci";
      # Full python3, not Minimal: OpenBao is https (_ssl).
      runtimeInputs = [ pkgs.python3 ];
      text = ''
        export SSL_CERT_FILE="${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
        exec python3 ${scripts}/_switch-ci.py "$@"
      '';
    };
}
