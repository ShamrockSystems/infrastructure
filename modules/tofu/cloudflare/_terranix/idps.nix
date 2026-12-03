# Zero Trust identity providers.
#
# Keycloak (modules/kubernetes/apps/keycloak.nix), realm `shamrock`, at
# https://id.shamrock.systems/realms/shamrock, in the hellebore cluster. It
# is replacing Pocket ID (decided 2026-12-03): passkey logins for people, as
# before, plus workload identity for pods. Until the cutover commit points
# the apps' allowed_idps at it, it is defined but unused; Pocket ID stays
# defined (and running on greennet) until Keycloak logins are confirmed, so
# rolling back is reverting that commit.
#
# There is deliberately no fallback. That was the operator's call: one IdP,
# phishing-resistant, and no email inbox that can open every app. With
# Keycloak in the cluster the cost is larger than it was with Pocket ID on
# greennet (operator's call again, 2026-12-03): a cluster outage, not just a
# greennet one, means no new Access session anywhere, ha.kerria.dev, WARP
# enrollment and herdr included, until the operator is home. Keep two or
# more passkeys registered.
#
# Pocket ID (modules/aspects/services/pocket-id.nix) replaced, on
# 2026-11-21, the three providers adopted on 2026-09-17: Entra and GitHub
# (OAuth apps whose secrets had lapsed) and the email one-time PIN. Recovery
# for a lost Pocket ID admin passkey is `pocket-id one-time-access-token
# <email>` on greennet.
#
# The endpoints are each provider's own, as its discovery document publishes
# them (/.well-known/openid-configuration). Access fetches the token and JWKS
# server-side through the same public name, so neither may sit behind
# Access.
#
# Client ids are public. Secrets come from sops (operator-only
# cloudflare.yaml) as TF_VAR_* at run time and never enter config.tf.json or
# the nix store. They do land in terraform.tfstate: for an attribute
# OpenTofu manages there is no way around that, since `sensitive` masks CLI
# output rather than storage. That file is gitignored and local-only.
# Keycloak's client secret is in the cluster's sops file too, where
# edp-keycloak-operator sets it on the client; the two must match.
#
# scim_config is omitted on purpose: the provider adds attributes the API never
# returns, so writing it out diffs on every plan. SCIM isn't used.
let
  account = import ../_account.nix;
  issuer = "https://id.shamrock.systems";
  keycloakIssuer = "${issuer}/realms/shamrock";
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
