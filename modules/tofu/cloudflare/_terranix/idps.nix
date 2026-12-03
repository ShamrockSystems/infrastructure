# Zero Trust identity providers: Keycloak, and nothing else.
#
# Keycloak (modules/kubernetes/apps/keycloak.nix), realm `shamrock`, at
# https://id.shamrock.systems/realms/shamrock, in the hellebore cluster:
# passkey logins for people, and workload identity for pods. It replaced
# Pocket ID on greennet on 2026-12-03, which had replaced, on 2026-11-21,
# the three providers adopted on 2026-09-17: Entra and GitHub (OAuth apps
# whose secrets had lapsed) and the email one-time PIN.
#
# There is deliberately no fallback. That was the operator's call: one IdP,
# phishing-resistant, and no email inbox that can open every app. With
# Keycloak in the cluster the cost is larger than it was with Pocket ID on
# greennet (operator's call again, 2026-12-03): a cluster outage, not just a
# greennet one, means no new Access session anywhere, ha.kerria.dev, WARP
# enrollment and herdr included, until the operator is home. Keep two or
# more passkeys registered.
#
# The endpoints are Keycloak's own, as its discovery document publishes them
# (/.well-known/openid-configuration). Access fetches the token and JWKS
# server-side through the same public name, so Keycloak must stay out from
# behind Access.
#
# The client id is public. The secret comes from sops (operator-only
# cloudflare.yaml) as TF_VAR_* at run time and never enters config.tf.json
# or the nix store. It does land in terraform.tfstate: for an attribute
# OpenTofu manages there is no way around that, since `sensitive` masks CLI
# output rather than storage. That file is gitignored and local-only. The
# same secret is in the cluster's sops file, where edp-keycloak-operator
# sets it on the client; the two must match.
#
# scim_config is omitted on purpose: the provider adds attributes the API never
# returns, so writing it out diffs on every plan. SCIM isn't used.
let
  account = import ../_account.nix;
  keycloakIssuer = "https://id.shamrock.systems/realms/shamrock";
in
{
  variable.keycloak_client_secret = {
    type = "string";
    sensitive = true;
    description = "Keycloak OIDC client secret (client cloudflare-access) for the Access identity provider.";
  };

  resource.cloudflare_zero_trust_access_identity_provider.idp_keycloak = {
    account_id = account;
    name = "Keycloak";
    type = "oidc";
    config = {
      client_id = "cloudflare-access";
      client_secret = "\${var.keycloak_client_secret}";
      auth_url = "${keycloakIssuer}/protocol/openid-connect/auth";
      token_url = "${keycloakIssuer}/protocol/openid-connect/token";
      certs_url = "${keycloakIssuer}/protocol/openid-connect/certs";
      pkce_enabled = true;
      scopes = [
        "openid"
        "email"
        "profile"
      ];
    };
  };
}
