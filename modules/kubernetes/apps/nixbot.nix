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
#                   Also the RBAC for nixbot's own ServiceAccount (ci/nixbot,
#                   whose 10-minute API token the VM carries: `kubernetesApi`,
#                   ./_kubernetes-token.nix), for the hellebore deploys
#                   (../../ci/effects.nix): see `deployer` below.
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

  # What the hellebore deploys need, and no more:
  #   nodes get/list/patch   read Ready, cordon and uncordon the target
  #   pods get/list          every pod on the node is ready again after
  #   VMIs get/list          where nixbot runs; nothing else moves
  #   VMIMs get/list         no migration already running (the gate)
  #   cephclusters get/list  Rook's health (.status.ceph.health), instead of
  #                          exec into the toolbox, which holds Ceph's admin key
  # and, in ci only, creating migrations: of nixbot, off the node.
  # Worst case with the token: cordon (or taint) nodes, or move nixbot. Node
  # patch can't read secrets or run anything.
  deployer = "nixbot-deployer";
  rbac = [
    {
      apiVersion = "rbac.authorization.k8s.io/v1";
      kind = "ClusterRole";
      metadata.name = deployer;
      rules = [
        {
          apiGroups = [ "" ];
          resources = [ "nodes" ];
          verbs = [
            "get"
            "list"
            "patch"
          ];
        }
        {
          apiGroups = [ "" ];
          resources = [ "pods" ];
          verbs = [
            "get"
            "list"
          ];
        }
        {
          apiGroups = [ "kubevirt.io" ];
          resources = [
            "virtualmachineinstances"
            "virtualmachineinstancemigrations"
          ];
          verbs = [
            "get"
            "list"
          ];
        }
        {
          apiGroups = [ "ceph.rook.io" ];
          resources = [ "cephclusters" ];
          verbs = [
            "get"
            "list"
          ];
        }
      ];
    }
    {
      apiVersion = "rbac.authorization.k8s.io/v1";
      kind = "ClusterRoleBinding";
      metadata.name = deployer;
      roleRef = {
        apiGroup = "rbac.authorization.k8s.io";
        kind = "ClusterRole";
        name = deployer;
      };
      subjects = [
        {
          kind = "ServiceAccount";
          name = "nixbot";
          inherit namespace;
        }
      ];
    }
    {
      apiVersion = "rbac.authorization.k8s.io/v1";
      kind = "Role";
      metadata = {
        name = deployer;
        inherit namespace;
      };
      rules = [
        {
          apiGroups = [ "kubevirt.io" ];
          resources = [ "virtualmachineinstancemigrations" ];
          verbs = [ "create" ];
        }
      ];
    }
    {
      apiVersion = "rbac.authorization.k8s.io/v1";
      kind = "RoleBinding";
      metadata = {
        name = deployer;
        inherit namespace;
      };
      roleRef = {
        apiGroup = "rbac.authorization.k8s.io";
        kind = "Role";
        name = deployer;
      };
      subjects = [
        {
          kind = "ServiceAccount";
          name = "nixbot";
          inherit namespace;
        }
      ];
    }
  ];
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
      ]
      ++ map builtins.toJSON rbac;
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
