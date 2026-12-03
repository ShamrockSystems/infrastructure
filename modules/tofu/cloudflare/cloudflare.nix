# The Cloudflare account, as an OpenTofu stack (../tofu.nix).
#
# Declaring the stack makes `cloudflare` a den class: an aspect anywhere in the
# tree writes `cloudflare.resource...` beside the service it fronts (Home
# Assistant's tunnel CNAME is in modules/aspects/services/home-assistant/, next
# to the tunnel it points at). What has no such home -- the provider, the
# identity provider, the WAF, mTLS, and records for things this repo doesn't
# run -- is the terranix under ./_terranix/, collected here at flake scope so
# it lands exactly once. On a host-scope include it would be emitted once per
# machine.
#
# ./_terranix/records/ is grouped by what the records are for -- email
# routing, GitHub Pages, SendGrid -- rather than by which zone they happen to
# sit in: most of these span several zones, and grouping by zone split every
# one of them across four files.
#
# Every .nix file under ./_terranix is loaded, so adding one is the whole
# change. That includes a one-shot `imports.nix` adopting pre-existing
# resources with `import` blocks: drop it in, apply, delete it.
#
#   nix build .#tofu-cloudflare.config
#   just tofu plan cloudflare / just tofu apply cloudflare
{ den, lib, ... }:
{
  # Zone and account ids, by name, for any aspect that writes Cloudflare
  # resources: `{ cloudflare, ... }:` then `cloudflare.zones."shamrock.systems"`.
  # Public identifiers, not secrets. The terranix under ./_terranix imports
  # the same files directly; it is evaluated by terranix, outside these args.
  _module.args.cloudflare = {
    zones = import ./_zones.nix;
    account = import ./_account.nix;
  };

  shamrock.tofu.stacks.cloudflare = {
    providers = p: [ p.cloudflare_cloudflare ];
    secretEnv = {
      # The provider reads its credential straight from the environment, so no
      # `variable` block is needed for it.
      CLOUDFLARE_API_TOKEN = "api_token";
      # Pocket ID's OIDC client secret for the Access identity provider.
      # Feeds a `variable` block -- see ./_terranix/idps.nix.
      TF_VAR_pocket_id_client_secret = "pocket_id_client_secret";
      # Keycloak's, for the identity provider replacing it (same file).
      TF_VAR_keycloak_client_secret = "keycloak_client_secret";
    };
  };

  den.aspects.cloudflare-account.cloudflare.imports = lib.filter (lib.hasSuffix ".nix") (
    lib.filesystem.listFilesRecursive ./_terranix
  );

  den.schema.flake.includes = [ den.aspects.cloudflare-account ];
}
