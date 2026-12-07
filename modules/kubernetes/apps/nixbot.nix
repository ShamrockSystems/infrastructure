# nixbot's cluster and Cloudflare sides. The VM itself is a host
# (../../hosts/nixbot/nixbot.nix, its `kubevirt` attr in ../../hosts.nix):
# its VirtualMachine, ClusterIP Service `nixbot-http` and network policy
# come from ./kubevirt-vms.nix like any VM's.
#
#   nixbot          (cluster, k8s) the HTTPRoute from the ingress Gateway to
#                   `nixbot-http`, and the Keycloak client `nixbot` for
#                   people's logins (./keycloak.nix webClients). Keycloak
#                   generates the client's secret; copy it into
#                   secrets/hosts/nixbot.yaml (`oidc-client-secret`) once:
#                     kubectl -n keycloak get secret \
#                       keycloak-client-web-nixbot-secret \
#                       -o jsonpath='{.data.clientSecret}' | base64 -d
#   nixbot-public   (greennet, cloudflare) the public name on the hellebore
#                   tunnel, behind Access with the operator policy, except
#                   GitHub's webhook path, which a second, more specific
#                   Access app bypasses: GitHub can't log in, and nixbot
#                   checks every delivery's HMAC signature against the
#                   webhook secret instead.
#
# One label under the zone (Universal SSL), like every public app.
{ cloudflare, ... }:
let
  namespace = "ci";
  publicName = "nixbot.shamrock.systems";
  webhookPath = "/webhooks/github";
in
{
  den.aspects.nixbot-app.k8s = {
    shamrock.keycloak.webClients.nixbot = {
      name = "nixbot (CI)";
      redirectUris = [ "https://${publicName}/auth/oidc/callback" ];
      # nixbot's OIDC login sends no code_challenge (auth.py, 21b4bfd).
      pkce = false;
    };

    applications.nixbot = {
      inherit namespace;
      # The namespace is kubevirt-vms' (the VM's).
      yamls = [
        (builtins.toJSON {
          apiVersion = "gateway.networking.k8s.io/v1";
          kind = "HTTPRoute";
          metadata = {
            name = "nixbot";
            inherit namespace;
          };
          spec = {
            parentRefs = [
              {
                name = "ingress";
                namespace = "istio-ingress";
              }
            ];
            hostnames = [ publicName ];
            rules = [
              {
                backendRefs = [
                  {
                    name = "nixbot-http";
                    port = 80;
                  }
                ];
              }
            ];
          };
        })
      ];
    };
  };

  den.aspects.nixbot-public.cloudflare =
    let
      inherit (cloudflare) account;
      keycloak = "\${cloudflare_zero_trust_access_identity_provider.idp_keycloak.id}";
    in
    {
      resource.cloudflare_dns_record.shamrock_systems_nixbot_cname = {
        zone_id = cloudflare.zones."shamrock.systems";
        name = publicName;
        type = "CNAME";
        content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      resource.cloudflare_zero_trust_access_application.nixbot = {
        account_id = account;
        name = "nixbot";
        type = "self_hosted";
        domain = publicName;
        session_duration = "24h";
        allowed_idps = [ keycloak ];
        auto_redirect_to_identity = true;
        policies = [
          {
            id = "\${cloudflare_zero_trust_access_policy.operator.id}";
            precedence = 1;
          }
        ];
      };

      resource.cloudflare_zero_trust_access_policy.nixbot_webhooks = {
        account_id = account;
        name = "nixbot webhooks (GitHub)";
        decision = "bypass";
        include = [ { everyone = { }; } ];
      };

      resource.cloudflare_zero_trust_access_application.nixbot_webhooks = {
        account_id = account;
        name = "nixbot webhooks";
        type = "self_hosted";
        domain = "${publicName}${webhookPath}";
        policies = [
          {
            id = "\${cloudflare_zero_trust_access_policy.nixbot_webhooks.id}";
            precedence = 1;
          }
        ];
      };
    };
}
