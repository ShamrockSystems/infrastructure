# The Cloudflare provider, and nothing else.
#
# No credential appears here or anywhere else in the store. The provider block
# is deliberately empty: the provider reads CLOUDFLARE_API_TOKEN from the
# environment, and the OpenTofu wrapper in modules/tofu/tofu.nix exports
# it straight out of sops at run time. A `variable` would only move the secret
# into a place it could leak from.
#
# Provider v5 renamed things -- it is `cloudflare_dns_record`, not
# `cloudflare_record`, and records carry `content`, not `value`.
#
# The WARP device profile and device settings (services/greennet-tunnel.nix)
# need Account > Zero Trust > Edit on the token, on top of its tunnel and
# Access scopes. Without it /devices/policy and /devices/settings answer 403
# code 10000, as the first apply did on 2026-11-21.
#
# Zone settings are also in reach of this token (Zone.Zone Settings:Edit), but
# are not adopted wholesale: there are 56 of them per zone. Take one
# deliberately when it matters:
#
#   resource.cloudflare_zone_setting.shamrock_always_use_https = {
#     zone_id    = zones."shamrock.systems";
#     setting_id = "always_use_https";
#     value      = "on";
#   };
{
  terraform = {
    required_version = ">= 1.6";
    required_providers.cloudflare = {
      source = "cloudflare/cloudflare";
      version = "~> 5.19";
    };
    # Local backend. State is gitignored, under .tofu/cloudflare/ -- the Nix is the source of truth,
    # and losing state costs a round of `tofu import`, not any DNS.
    backend.local.path = "terraform.tfstate";
  };

  provider.cloudflare = { };
}
