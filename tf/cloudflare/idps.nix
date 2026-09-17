# Zero Trust identity providers -- adopted 2026-09-17.
#
# The two OAuth providers carry a client_secret. Cloudflare never returns it, so
# adoption alone would have left it unmanaged -- but the secrets on the account
# had expired, so these are written rather than merely recorded.
#
# The values come from sops as TF_VAR_* at run time and never enter
# config.tf.json or the nix store. They do enter terraform.tfstate: for an
# attribute OpenTofu manages there is no way around that, since `sensitive`
# masks CLI output rather than storage. That file is gitignored and local-only.
#
# scim_config is omitted on purpose too. The API reports only enabled and the
# three deprovision flags; the provider adds identity_update_behavior and a
# computed scim_base_url that Cloudflare never returns, so writing the block out
# diffs on every plan. Leaving it off matches what the API actually stores. SCIM
# is disabled on all three providers, so nothing is given up.
let
  account = import ./account.nix;
in
{
  # Values arrive as TF_VAR_* from sops at run time (see the secretEnv mapping in
  # modules/aspects/terranix.nix), so the plaintext never enters config.tf.json
  # or the nix store. It does land in terraform.tfstate, which is unavoidable for
  # an attribute OpenTofu manages -- `sensitive` masks CLI output, not storage.
  variable.entra_client_secret = {
    type = "string";
    sensitive = true;
    description = "Entra/Azure AD OAuth client secret for the Access identity provider.";
  };
  variable.github_client_secret = {
    type = "string";
    sensitive = true;
    description = "GitHub OAuth client secret for the Access identity provider.";
  };

  resource.cloudflare_zero_trust_access_identity_provider = {
    idp_entra = {
      account_id = account;
      config = {
        client_secret = "\${var.entra_client_secret}";
        client_id = "45d32092-31fb-4219-9e71-4b726f5a1373";
        conditional_access_enabled = false;
        directory_id = "7380c786-e737-424b-b1ff-fa4e2ff85ef4";
        support_groups = true;
      };
      name = "Azure AD";
      type = "azureAD";
    };
    idp_github = {
      account_id = account;
      config = {
        client_secret = "\${var.github_client_secret}";
        client_id = "766ddc24d7fc3c77151e";
      };
      name = "GitHub";
      type = "github";
    };
    idp_onetimepin = {
      account_id = account;
      config = { };
      name = "";
      type = "onetimepin";
    };
  };
}
