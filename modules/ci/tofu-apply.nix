# OpenBao policy/roles and wrapper package for `tofu-apply-cloudflare`
# (phase 4 of ~/plans/iac-deploys.md):
#
#   tofu-apply-cloudflare-plan   reads kv/data/tofu/{cloudflare-ro,state-ro,state-passphrase}
#   tofu-apply-cloudflare-auto   reads kv/data/tofu/{cloudflare-auto,state-rw,state-passphrase}
#
# Bound to `main` pushes (`ref:refs/heads/main`) and manual runs
# (`schedule:manual`) of effect `default.tofu-apply-cloudflare` /
# `tofu-apply-cloudflare`. Never holds `kv/data/tofu/cloudflare-full`: that
# secret is only readable with the short-lived orphan token minted by
# `grants` (`approved-tofu-cloudflare`, ../kubernetes/apps/grants.nix) after
# operator passkey approval.
{ den, inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  cloudflareEffectNames = [
    "default.tofu-apply-cloudflare"
    "tofu-apply-cloudflare"
  ];
  allowedSubs = [
    "repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main"
    "repo:github:ShamrockSystems/infrastructure:schedule:manual"
  ];
  mkRole =
    {
      roleName,
      policyAttr,
      ttl,
    }:
    {
      backend = "\${vault_jwt_auth_backend.nixbot.path}";
      role_name = roleName;
      role_type = "jwt";
      user_claim = "effect";
      bound_audiences = [ "openbao" ];
      bound_claims_type = "glob";
      bound_claims = {
        sub = builtins.concatStringsSep "," allowedSubs;
        effect = builtins.concatStringsSep "," cloudflareEffectNames;
      };
      token_policies = [ "\${vault_policy.${policyAttr}.name}" ];
      token_no_default_policy = true;
      inherit ttl;
      max_ttl = ttl;
    };
in
{
  den.aspects.tofu-apply-config.openbao = {
    resource.vault_policy.tofu_apply_cloudflare_plan = {
      name = "tofu-apply-cloudflare-plan";
      policy = ''
        path "kv/data/tofu/cloudflare-ro" {
          capabilities = ["read"]
        }
        path "kv/data/tofu/state-ro" {
          capabilities = ["read"]
        }
        path "kv/data/tofu/state-passphrase" {
          capabilities = ["read"]
        }
        path "auth/token/revoke-self" {
          capabilities = ["update"]
        }
      '';
    };

    resource.vault_jwt_auth_backend_role.tofu_apply_cloudflare_plan =
      let
        r = mkRole {
          roleName = "tofu-apply-cloudflare-plan";
          policyAttr = "tofu_apply_cloudflare_plan";
          ttl = 120;
        };
      in
      {
        inherit (r)
          backend
          role_name
          role_type
          user_claim
          bound_audiences
          bound_claims_type
          bound_claims
          token_policies
          token_no_default_policy
          ;
        token_ttl = r.ttl;
        token_max_ttl = r.max_ttl;
      };

    resource.vault_policy.tofu_apply_cloudflare_auto = {
      name = "tofu-apply-cloudflare-auto";
      policy = ''
        path "kv/data/tofu/cloudflare-auto" {
          capabilities = ["read"]
        }
        path "kv/data/tofu/state-rw" {
          capabilities = ["read"]
        }
        path "kv/data/tofu/state-passphrase" {
          capabilities = ["read"]
        }
        path "auth/token/revoke-self" {
          capabilities = ["update"]
        }
      '';
    };

    resource.vault_jwt_auth_backend_role.tofu_apply_cloudflare_auto =
      let
        r = mkRole {
          roleName = "tofu-apply-cloudflare-auto";
          policyAttr = "tofu_apply_cloudflare_auto";
          ttl = 300;
        };
      in
      {
        inherit (r)
          backend
          role_name
          role_type
          user_claim
          bound_audiences
          bound_claims_type
          bound_claims
          token_policies
          token_no_default_policy
          ;
        token_ttl = r.ttl;
        token_max_ttl = r.max_ttl;
      };
  };

  den.schema.flake.includes = [ den.aspects.tofu-apply-config ];

  flake.packages.x86_64-linux.tofu-apply =
    let
      scripts = inputs.nixpkgs.lib.fileset.toSource {
        root = ./.;
        fileset = inputs.nixpkgs.lib.fileset.unions [
          ./_ci_common.py
          ./_tofu_common.py
          ./_tofu-apply.py
        ];
      };
    in
    pkgs.writeShellApplication {
      name = "tofu-apply";
      runtimeInputs = with pkgs; [
        cacert
        python3
      ];
      text = ''
        export SSL_CERT_FILE="${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
        export NIX_SSL_CERT_FILE="$SSL_CERT_FILE"
        exec python3 ${scripts}/_tofu-apply.py "$@"
      '';
    };
}
