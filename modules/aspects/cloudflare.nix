# The Cloudflare account, as Nix.
#
# Attached at flake scope so it is collected exactly once. Putting it on
# den.default.includes would reach every host scope and emit each record once
# per machine.
#
# Records live under tf/cloudflare/services/, grouped by what they are for --
# email routing, GitHub Pages, SendGrid -- rather than by which zone they
# happen to sit in. Most of these services span several zones, so grouping by
# zone split every one of them across four files.
#
# A record whose home is a single service owned elsewhere lives with that
# service instead: Home Assistant's tunnel CNAME is in
# modules/aspects/services/home-assistant.nix, beside the tunnel it points at.
{
  den,
  inputs,
  lib,
  ...
}:
let
  servicesDir = ../../tf/cloudflare/services;

  serviceFiles = lib.optionals (builtins.pathExists servicesDir) (
    map (f: servicesDir + "/${f}") (
      lib.filter (lib.hasSuffix ".nix") (builtins.attrNames (builtins.readDir servicesDir))
    )
  );
in
{
  den.aspects.cloudflare.terranix.imports =
  [
    ../../tf/cloudflare/provider.nix
  ]
  ++ serviceFiles
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/idps.nix) ../../tf/cloudflare/idps.nix
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/waf.nix) ../../tf/cloudflare/waf.nix
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/mtls.nix) ../../tf/cloudflare/mtls.nix
  # One-shot adoption of pre-existing records. Present only until the first
  # apply has pulled them into state, then deleted.
  ++ lib.optional (builtins.pathExists ../../tf/cloudflare/imports.nix) ../../tf/cloudflare/imports.nix;

  den.schema.flake.includes = [ den.aspects.cloudflare ];

  # Client certificates for the mTLS in front of Home Assistant. The private
  # key stays on the workstation; only the CSR and the signed certificate are
  # ever shared.  just mtls-key / just mtls-p12
  flake.packages.x86_64-linux.mtls-client-cert = import ../../mtls/client-cert.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };
}
