# The hellebore cluster's OpenBao (../../kubernetes/apps/openbao.nix), as an
# OpenTofu stack (../tofu.nix): its auth methods, roles and policies. Like
# the Cloudflare stack, `openbao` is a den class, so an aspect writes the
# roles and policies it needs beside what uses them (the backup job's are in
# the app file); this file holds what is shared: the provider and the auth
# methods everyone logs in through.
#
# Credentials: none from sops. The provider uses the operator's own token,
# from `bao login -method=oidc` (~/.vault-token, which the provider reads as
# the CLI does), so plans and applies run as the operator and say so in the
# audit log (skip_child_token: no child token in between). Only the operator
# can plan or apply. There is no root token to fall back on; break-glass is
# `just bao root`.
#
# Not here: what the init ceremony bootstraps (the `admin` policy and the
# `oidc` login the operator uses to reach this stack at all), so a bad apply
# can't lock the operator out; `just bao bootstrap` owns those. And never a
# secret value (the GitHub App key, later): the state would hold it in clear.
# The operator writes those with the CLI.
#
# Auth methods:
#   kubernetes  pods, by ServiceAccount (TokenReview with OpenBao's own
#               ServiceAccount, which is bound to system:auth-delegator).
#               Roles name an audience, so a pod logs in with a projected
#               token meant for OpenBao, never its API token.
#   nixbot      nixbot's workload-identity ID tokens for effects
#               (docs/WORKLOAD_IDENTITY.md in nixbot), checked against its
#               JWKS, fetched from its in-cluster Service because the public
#               name is behind Access; `iss` stays the public URL.
#   keycloak    the realm's tokens (workload identity: herdr), JWKS from
#               Keycloak's in-cluster Service, `iss` the public issuer.
# Roles on nixbot and keycloak come with what uses them (SSH CA, GitHub).
# Also mounts `kv` (KV v2) for CI's IaC and switch deploy tokens.
#
#   nix build .#tofu-openbao.config
#   bao login -method=oidc, then just tofu plan openbao / just tofu apply openbao
{ den, ipam, ... }:
let
  cluster = ipam.kubernetes.clusters.hellebore;
  wi = import ../../kubernetes/apps/_workload-identity.nix;
  nixbotPublicUrl = "https://nixbot.shamrock.systems";
in
{
  shamrock.tofu.stacks.openbao = {
    providers = p: [ p.hashicorp_vault ];
  };

  den.aspects.openbao-config.openbao = {
    provider.vault = {
      address = "https://${cluster.loadBalancers.addresses.openbao.name}";
      skip_child_token = true;
    };

    resource.vault_auth_backend.kubernetes = {
      type = "kubernetes";
      path = "kubernetes";
      description = "Pods, by ServiceAccount (projected tokens, audience per role)";
    };
    # OpenBao runs in the cluster: it reads its own ServiceAccount token and
    # CA for the TokenReview calls.
    resource.vault_kubernetes_auth_backend_config.kubernetes = {
      backend = "\${vault_auth_backend.kubernetes.path}";
      kubernetes_host = "https://kubernetes.default.svc.cluster.local";
    };

    resource.vault_jwt_auth_backend.nixbot = {
      type = "jwt";
      path = "nixbot";
      description = "nixbot effects' workload-identity ID tokens";
      jwks_url = "http://nixbot-http.ci.svc.cluster.local/.well-known/jwks.json";
      bound_issuer = nixbotPublicUrl;
    };

    resource.vault_jwt_auth_backend.keycloak = {
      type = "jwt";
      path = "keycloak";
      description = "Keycloak realm ${wi.realm} (workload identity)";
      jwks_url = "${wi.serviceUrl}/realms/${wi.realm}/protocol/openid-connect/certs";
      bound_issuer = wi.issuer;
    };

    resource.vault_mount.kv = {
      path = "kv";
      type = "kv";
      options = {
        version = "2";
      };
      description = "Shared secrets (modules/tofu/openbao/openbao.nix)";
    };
  };

  den.schema.flake.includes = [ den.aspects.openbao-config ];
}
