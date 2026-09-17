# The Cloudflare account, as Nix.
#
# Attached at flake scope so it is collected exactly once. Putting it on
# den.default.includes would reach every host scope and emit each record once
# per machine.
#
# Record files under tf/cloudflare/zones/ were transcribed from the live
# account once, when the zones predated this repo. From here on they are the
# source of truth, and the dashboard is not.
{ den, lib, ... }:
let
  zonesDir = ../../tf/cloudflare/zones;

  zoneFiles = lib.optionals (builtins.pathExists zonesDir) (
    map (f: zonesDir + "/${f}") (
      lib.filter (lib.hasSuffix ".nix") (builtins.attrNames (builtins.readDir zonesDir))
    )
  );
in
{
  den.aspects.cloudflare.terranix.imports = [
    ../../tf/cloudflare/provider.nix
  ]
  ++ zoneFiles
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/tunnels.nix) ../../tf/cloudflare/tunnels.nix
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/access.nix) ../../tf/cloudflare/access.nix
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/idps.nix) ../../tf/cloudflare/idps.nix
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/waf.nix) ../../tf/cloudflare/waf.nix
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/mtls.nix) ../../tf/cloudflare/mtls.nix
  # One-shot adoption of pre-existing records. Present only until the first
  # apply has pulled them into state, then deleted.
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/imports.nix)
    ../../tf/cloudflare/imports.nix;

  den.schema.flake.includes = [ den.aspects.cloudflare ];
}
