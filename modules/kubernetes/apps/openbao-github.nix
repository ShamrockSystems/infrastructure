# GitHub installation tokens from OpenBao, for herdr's agents: B2 of the
# OpenBao work (~/plans/openbao-token-broker.md on herdr). herdr held the
# Shamrock Agents app's private key and minted its own tokens
# (herdr-gh-token, ../../aspects/services/herdr/_guest.nix); now OpenBao
# holds the key and herdr gets an hour-long token it can't widen.
#
#   herdr  /run/keycloak/token (its pod's ServiceAccount token)
#     --client_credentials, federated-jwt--> Keycloak: access token,
#        azp=herdr, aud includes "openbao" (the audience mapper below)
#     --> OpenBao auth/keycloak/login role=herdr  (65-minute token)
#     --> github/token/herdr: the `herdr` permission set
#
# The engine: rknightion/openbao-plugin-secrets-github, built from a
# pinned, reviewed commit (./_openbao-github-plugin.nix) into the OpenBao
# image's plugin_directory and registered here by its sha256. A permission
# set fixes the installation, repositories and permissions server-side;
# herdr's policy reaches only github/token/herdr, never the bare
# github/token (any scope the app holds) or the config.
#
# The permission set is what the app is installed with (see githubApp in
# _guest.nix): contents, pull requests and issues write, metadata read, on
# ShamrockSystems/infrastructure. Never checks, statuses, workflows or
# administration.
#
# Leases: the plugin returns each token as a lease, and OpenBao revokes a
# lease (DELETE /installation/token at GitHub) when the login token that
# minted it is revoked or expires (checked against a fake GitHub, 2026-12-10:
# revoke, and a 20 s login token's expiry, each revoked the GitHub token).
# So the login token lives 65 minutes, longer than GitHub's one hour, and
# herdr-gh-token never revokes it.
#
# The App key is not here or in any state: the operator writes it once with
#   bao write github/config app_id=<app id> prv_key=@<key>.pem
# (PKCS#1 PEM). It can't be read back (`<configured>`).
{ den, ... }:
let
  gh = import ./_openbao-github-plugin.nix;
  mount = "github";
  set = "herdr";
  app = {
    installationId = 189245581;
    repositories = [ "infrastructure" ];
  };
in
{
  den.aspects.openbao-github.k8s = {
    # herdr's Keycloak client (a VM with `identity`, ./kubevirt-vms.nix):
    # its access tokens also name OpenBao, which the login role requires.
    shamrock.keycloak.workloads.herdr.audiences = [ "openbao" ];
  };

  den.aspects.openbao-github-config.openbao =
    { pkgs, ... }:
    let
      plugin = gh { inherit pkgs; };
    in
    {
      # Versioned: the plugin reports its version, and OpenBao files an
      # unversioned registration under it, which the provider then can't
      # read back ("root object was present, but now absent", 2026-12-10).
      resource.vault_plugin.github = {
        type = "secret";
        name = mount;
        version = "v${plugin.version}";
        inherit (plugin) command sha256;
      };
      resource.vault_mount.github = {
        path = mount;
        type = "\${vault_plugin.github.name}";
        plugin_version = "\${vault_plugin.github.version}";
        description = "GitHub App installation tokens (modules/kubernetes/apps/openbao-github.nix)";
      };

      resource.vault_generic_endpoint.github_permissionset_herdr = {
        path = "\${vault_mount.github.path}/permissionset/${set}";
        ignore_absent_fields = true;
        data_json = builtins.toJSON {
          installation_id = app.installationId;
          inherit (app) repositories;
          permissions = {
            contents = "write";
            pull_requests = "write";
            issues = "write";
            metadata = "read";
          };
        };
      };

      resource.vault_policy.herdr_github = {
        name = "herdr-github";
        policy = ''
          path "${mount}/token/${set}" {
            capabilities = ["read"]
          }
        '';
      };

      resource.vault_jwt_auth_backend_role.herdr = {
        backend = "\${vault_jwt_auth_backend.keycloak.path}";
        role_name = "herdr";
        role_type = "jwt";
        user_claim = "azp";
        bound_audiences = [ "openbao" ];
        bound_claims = {
          azp = "herdr";
        };
        token_policies = [ "\${vault_policy.herdr_github.name}" ];
        token_no_default_policy = true;
        # Outlives the GitHub token minted with it (one hour): see above.
        token_ttl = 3900;
        token_max_ttl = 3900;
      };
    };

  den.schema.flake.includes = [ den.aspects.openbao-github-config ];
}
