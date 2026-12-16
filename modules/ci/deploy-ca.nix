# The deploy SSH CA: OpenBao signs short-lived SSH certificates for CI's
# deploy effects (./effects.nix), so nixbot needs no standing deploy key.
# B1 of the OpenBao work (~/plans/openbao-token-broker.md on herdr).
#
#   deploy effect --nixbot-id-token openbao--> ID token (5 min, RS256)
#     --> OpenBao auth/nixbot/login role=deploy        (../tofu/openbao/)
#     --> ssh-deploy/sign/deploy, a fresh ed25519 key, 10-minute certificate
#     --> deploy@<host>: authorized_keys `cert-authority,principals=...`
#
# Who can get one: an ID token from nixbot (checked against its JWKS) for
# audience `openbao`, from a push to main or the `manual` schedule ("Run
# now", which nixbot gives repository admins only), for an effect whose
# name is `default.deploy-*` (push) or `deploy-*` (schedule). Pull request
# effects carry `sub` ...:pull_request and never match; nor does any other
# effect (the render, deploy-plan).
#
# What it can sign: the jwt role's user_claim is `effect`, so each effect is
# its own entity alias, named after itself, and the ssh role allows exactly
# that alias name as a principal (allowed_users_template), plus
# `deploy-jump`. A host's deploy user accepts only its own effect's name
# (../aspects/deploy-target.nix), so deploy-hellebore0's certificate can't
# log into hellebore1, which today's one shared key can. Per-effect aliases
# also mean two effects logging in at once can't see each other's name (a
# shared `sub` alias with the effect in its metadata would race).
# Checked against a real `bao server -dev` 2.6.6 (2026-12-09): the effect's
# own principal signs; another host's, an empty list, a pull request's
# token, another branch's, another schedule's, the render effect's and a
# wrong audience are all refused.
#
# The certificate: 10 minutes, ed25519 user keys only, one extension,
# permit-port-forwarding, which deploy-jump needs for `-W` (sshd intersects
# a certificate's extensions with the authorized_keys options, and every
# deploy line is `restrict`, so the deploy user still gets no forwarding).
# A deploy outlives one certificate (a hellebore's health wait alone is 10
# minutes), so the effects re-sign the same key before any new connection
# when theirs is 4 minutes old (deploySsh in ./effects.nix). An established
# connection is not cut when its certificate expires.
#
# The CA's private key is generated inside OpenBao and never leaves it.
# Its public key is keys.deployCa (keys/default.nix), read once after the
# first apply (GET /v1/ssh-deploy/public_key, unauthenticated). Until it is
# set, hosts don't trust the CA and effects don't ask for certificates.
#
# Migration, no window without deploys (the plan):
#   1. this file applied (`just tofu apply openbao`), keys.deployCa set:
#      hosts accept both the CA and keys.nixbotDeploy; effects present a
#      certificate and the static key, and say when OpenBao failed them.
#   2. after a round of deploys has used certificates: keys.nixbotDeploy =
#      null, and the operator deletes deploy-ssh-key from nixbot.yaml.
#      Done 2026-12-10, after #63's round, in which every path logged in
#      with a certificate (sshd: ED25519-CERT on every target and on
#      deploy-jump for the Pis). Since then a deploy needs OpenBao: when it
#      is down, deploys fail ("deploy-ssh: no certificate from OpenBao"),
#      and the operator's own `just switch` is the way in.
# Break-glass is unchanged: the operator's `just switch` from hawthorn, with
# their own key, doesn't touch OpenBao.
{ den, lib, ... }:
let
  ca = import ./_deploy-ca.nix;
  # A signing role for one fixed principal that only an approval's token
  # may use (grants' approved-* token roles, ../kubernetes/apps/grants.nix);
  # no policy here grants it. No extensions: neither the Arista's CLI nor a
  # host's deploy user (`restrict`) needs a pty or forwarding.
  approvedRole = principal: {
    backend = "\${vault_mount.ssh_deploy.path}";
    name = principal;
    key_type = "ca";
    allow_user_certificates = true;
    allow_host_certificates = false;
    allowed_users = principal;
    default_user = principal;
    allowed_extensions = "";
    default_extensions = { };
    allowed_user_key_config = [
      {
        type = "ed25519";
        lengths = [ 0 ];
      }
    ];
    ttl = "600";
    max_ttl = "600";
    depends_on = [ "vault_ssh_secret_backend_ca.deploy" ];
  };
in
{
  den.aspects.deploy-ca-config.openbao = {
    resource.vault_mount.ssh_deploy = {
      path = ca.mount;
      type = "ssh";
      description = "SSH CA for CI's deploys (modules/ci/deploy-ca.nix)";
      default_lease_ttl_seconds = 600;
      max_lease_ttl_seconds = 600;
    };
    resource.vault_ssh_secret_backend_ca.deploy = {
      backend = "\${vault_mount.ssh_deploy.path}";
      generate_signing_key = true;
      key_type = "ed25519";
    };

    # The Arista's (./_deploy-ca.nix; only approved-switch-arista may sign),
    # and one per approval-only host (approved-host-<host>).
    resource.vault_ssh_secret_backend_role = {
      deploy = {
        backend = "\${vault_mount.ssh_deploy.path}";
        name = ca.sshRole;
        key_type = "ca";
        allow_user_certificates = true;
        allow_host_certificates = false;
        allowed_users_template = true;
        allowed_users = "{{identity.entity.aliases.\${vault_jwt_auth_backend.nixbot.accessor}.name}},${ca.jumpPrincipal}";
        allowed_extensions = "permit-port-forwarding";
        default_extensions = {
          permit-port-forwarding = "";
        };
        allowed_user_key_config = [
          {
            type = "ed25519";
            lengths = [ 0 ];
          }
        ];
        ttl = "600";
        max_ttl = "600";
        depends_on = [ "vault_ssh_secret_backend_ca.deploy" ];
      };
      arista_approved = approvedRole ca.aristaPrincipal;
    }
    // lib.listToAttrs (
      map (h: lib.nameValuePair "${h}_approved" (approvedRole (ca.approvedPrincipal h))) ca.approvedHosts
    );

    resource.vault_policy.ssh_deploy = {
      name = "ssh-deploy";
      policy = ''
        path "${ca.mount}/sign/${ca.sshRole}" {
          capabilities = ["update"]
        }
        # The effect drops its token once it has its certificate (no default
        # policy, which would grant this).
        path "auth/token/revoke-self" {
          capabilities = ["update"]
        }
      '';
    };

    resource.vault_jwt_auth_backend_role.deploy = {
      backend = "\${vault_jwt_auth_backend.nixbot.path}";
      role_name = ca.jwtRole;
      role_type = "jwt";
      user_claim = "effect";
      bound_audiences = [ ca.audience ];
      bound_claims_type = "glob";
      # Comma-separated alternatives. No `*` in the subs, so glob matching
      # treats them literally.
      bound_claims = {
        sub = builtins.concatStringsSep "," [
          "repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main"
          "repo:github:ShamrockSystems/infrastructure:schedule:manual"
        ];
        effect = "default.deploy-*,deploy-*";
      };
      token_policies = [ "\${vault_policy.ssh_deploy.name}" ];
      token_no_default_policy = true;
      token_ttl = 600;
      token_max_ttl = 600;
    };
  };

  den.schema.flake.includes = [ den.aspects.deploy-ca-config ];
}
