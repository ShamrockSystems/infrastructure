# deploy-easysmart's driver (./_easysmart-ci.py), phase 5 of
# ~/plans/iac-deploys.md. The effect itself is in ./effects.nix; the
# approval side is grants' `switch-deploy/easysmart` target
# (../kubernetes/apps/grants.nix: token role `approved-switch-easysmart`,
# which reads only kv/switches/easysmart); the path is deploy-jump on
# greennet (../aspects/services/wg-deploy.nix), which forwards this effect's
# certificate, and no other, to the switch's web UI.
#
# The password goes into OpenBao once, by the operator, from hawthorn
# (secrets/easysmart.yaml stays for `just easysmart apply`):
#   bao kv put kv/switches/easysmart admin-password=<the switch's password>
{ inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  inherit (inputs.nixpkgs) lib;
in
{
  flake.packages.x86_64-linux.easysmart-ci =
    let
      scripts = lib.fileset.toSource {
        root = ./.;
        fileset = lib.fileset.unions [
          ./_ci_common.py
          ./_easysmart-ci.py
        ];
      };
    in
    pkgs.writeShellApplication {
      name = "easysmart-ci";
      # Full python3, not Minimal: OpenBao is https (_ssl).
      runtimeInputs = [ pkgs.python3 ];
      text = ''
        export SSL_CERT_FILE="${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
        exec python3 ${scripts}/_easysmart-ci.py "$@"
      '';
    };
}
