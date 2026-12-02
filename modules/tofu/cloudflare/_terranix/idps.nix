# Zero Trust identity providers: Pocket ID, and nothing else.
#
# Pocket ID (modules/aspects/services/pocket-id.nix) is a passkey-only OIDC
# provider on greennet at https://id.shamrock.systems. It replaced, on
# 2026-11-21, the three providers adopted on 2026-09-17: Entra and GitHub
# (OAuth apps whose secrets had lapsed and which no longer worked) and the
# email one-time PIN.
#
# There is deliberately no fallback. That was the operator's call: one IdP,
# phishing-resistant, and no email inbox that can open every app. The cost is
# that a Pocket ID outage or lost passkeys means no new Access session
# anywhere, ha.kerria.dev included. Keep two or more passkeys registered.
# Recovery for a lost admin passkey is `pocket-id one-time-access-token
# <email>` on greennet.
#
# The endpoints are Pocket ID's own, as its discovery document publishes them
# (/.well-known/openid-configuration). Access fetches the token and JWKS
# server-side through the same public name, so Pocket ID must stay out from
# behind Access.
#
# The client id is public. The secret comes from sops as TF_VAR_* at run time
# and never enters config.tf.json or the nix store. It does land in
# terraform.tfstate: for an attribute OpenTofu manages there is no way around
# that, since `sensitive` masks CLI output rather than storage. That file is
# gitignored and local-only.
#
# scim_config is omitted on purpose: the provider adds attributes the API never
# returns, so writing it out diffs on every plan. SCIM isn't used.
let
  account = import ../_account.nix;
  issuer = "https://id.shamrock.systems";
in
{
  variable.pocket_id_client_secret = {
    type = "string";
    sensitive = true;
    description = "Pocket ID OIDC client secret for the Access identity provider.";
  };

  resource.cloudflare_zero_trust_access_identity_provider.idp_pocket_id = {
    account_id = account;
    name = "Pocket ID";
    type = "oidc";
    config = {
      client_id = "8aa33e3f-def2-4644-bdd0-c7c1ba4f5273";
      client_secret = "\${var.pocket_id_client_secret}";
      auth_url = "${issuer}/authorize";
      token_url = "${issuer}/api/oidc/token";
      certs_url = "${issuer}/.well-known/jwks.json";
      pkce_enabled = true;
      scopes = [
        "openid"
        "email"
        "profile"
      ];
    };
  };
}
