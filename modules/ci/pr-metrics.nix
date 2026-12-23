# pr-metrics: numbers about a change for its reviewer and the operator
# (size by area, whitespace churn, comment share, Go test ratio and
# complexity growth, rework, docs growth, new knobs and migrations).
# See ./_pr-metrics.py; its flags are advisory.
#
#   nix run .#pr-metrics -- [<base>] [<head>] [--json]
{ inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
in
{
  flake.packages.x86_64-linux.pr-metrics = pkgs.writeShellApplication {
    name = "pr-metrics";
    runtimeInputs = with pkgs; [
      python3
      git
      gocyclo
    ];
    text = ''
      exec python3 -I ${./_pr-metrics.py} "$@"
    '';
  };
}
