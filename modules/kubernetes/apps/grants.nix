# Elevated access for the coding agents and approval gates for CI's IaC/switch
# deploys, approved by the operator from any browser: step 6 of the OpenBao
# work (~/plans/openbao-token-broker.md) and phase 3 of ~/plans/iac-deploys.md.
#
#   agent in herdr: herdr-grant ssh dandelion0 1h "why"
#     --> POST /v1/requests to this service, in-cluster, with herdr's Keycloak
#         access token (azp=herdr, aud includes "grants")
#   nixbot effect: tofu-apply-cloudflare / deploy-easysmart / deploy-arista /
#     deploy-greennet
#     --> POST /v1/requests with a nixbot ID token (aud="grants", sub on
#         main or schedule:manual, effect in the target's allowlist)
#     <-- https://grants.shamrock.systems/r/<id>, which the requester passes on
#   operator opens the link: Cloudflare Access (operator policy), then the
#     service's own Keycloak login (client `grants`, public + PKCE,
#     max_age=300: a passkey within five minutes), shows who asked for
#     what and why (or the commit/PR and full plan/diff), Approve
#     --> OpenBao auth/keycloak/login role=operator-grants, with the
#         OPERATOR'S access token (bound to keys.operatorKeycloakSub and
#         azp=grants), then ssh-agent/sign/agent-ops, kubernetes/creds/
#         agents-admin, or auth/token/create/approved-*, then revoke-self
#   requester's poll gets the credential/token once:
#     ~/.ssh/certs/<host>-cert.pub, ~/.kube/<cluster>-admin.yaml, or a
#     30-minute orphan OpenBao token for that one deploy.
#
# Why a service at all: OpenBao can't hold a request until someone approves
# it (control groups are Vault Enterprise). Why it signs as the operator:
# the service then has no standing power to sign anything. Someone who
# takes it over gets a cert or token only while the operator is approving,
# and only what OpenBao lets the operator's token do here (the policy
# below). herdr and nixbot can ask but never sign: their OpenBao roles have
# no path here, and their tokens are refused as approvers.
#
# SSH: an OpenBao SSH CA (`ssh-agent`, generated inside OpenBao). Hosts trust
# it beside hawthorn's agent CA (keys.agentCaOpenbao, ../../aspects/
# agent-access.nix): the same `Match User shamrock` and per-host principal
# `agent-ops-<host>`, so a grant for one host is refused on every other.
# Only herdr's own public key (keys.herdrAgent) is signed, so a leaked
# certificate is useless without herdr's private key. 12 h at most;
# extension permit-pty only (nothing forwards through a Tier 2 login).
#
# Kubernetes: OpenBao's kubernetes engine asks the API server for a token
# of the ServiceAccount grants/agents-admin, bound to cluster-admin below.
# OpenBao may create tokens for that one account and nothing else here;
# a token can't be revoked, so it lives exactly the granted TTL (10 min to
# 12 h). The API server records it as system:serviceaccount:grants:
# agents-admin.
#
# State is in memory, one replica: a restart forgets pending requests and
# uncollected credentials; agents ask again. Requests expire after an
# hour, an approved credential waits 30 minutes for its agent.
#
# The UI is public through the hellebore tunnel, behind Access; the agents'
# API is a separate port, in-cluster only, reached by herdr through its
# network policy (../../hosts.nix).
#
# Discord (optional, ./_grants/discord.go): one message per request in the
# operator's channel, posted when an agent asks (with the approval link)
# and edited as it is approved, collected, denied or expires. The webhook
# URL is a secret: `grants/discord-webhook` in the cluster's sops file,
# delivered by the nodes as the Secret grants/grants-discord once
# shamrock.kubernetes.grants.discordWebhook is on (hellebore-node.nix).
# The pod mounts it optionally and re-reads it per post, so turning it on
# or rotating the URL needs no restart (a Secret volume updates within a
# minute or so). Never posted: credentials; mentions are off.
{
  den,
  cloudflare,
  ipam,
  keys,
  secrets,
  ...
}:
let
  namespace = "grants";
  app = "grants";
  publicName = "grants.shamrock.systems";
  wi = import ./_workload-identity.nix;
  cluster = ipam.kubernetes.clusters.hellebore;

  uiPort = 8080;
  apiPort = 8081;

  sshMount = "ssh-agent";
  sshRole = "agent-ops";
  k8sMount = "kubernetes";
  k8sRole = "agents-admin";
  k8sServiceAccount = "agents-admin";
  baoRole = "operator-grants";
  discordSecret = "grants-discord";
  discordDir = "/run/grants-discord";

  nixbotIssuer = "https://nixbot.shamrock.systems";
  nixbotInternal = "http://nixbot-http.ci.svc.cluster.local";
  nixbotSubs = [
    "repo:github:ShamrockSystems/infrastructure:ref:refs/heads/main"
    "repo:github:ShamrockSystems/infrastructure:schedule:manual"
  ];
  repoUrl = "https://github.com/ShamrockSystems/infrastructure";

  deployCa = import ../../ci/_deploy-ca.nix;

  # CI approval targets ("kind/target"): the OpenBao token role minted on
  # approval, which nixbot effects may ask for it, the KV paths that token
  # may read, the SSH signing roles it may use, and how long and how often
  # (a host deploy re-signs its 10-minute certificate every 4 minutes
  # through a copy, a `try` and up to 5 minutes of health checks, after up
  # to 30 minutes' wait for the deploy lock).
  approvalTargets =
    builtins.mapAttrs
      (
        _: t:
        {
          signPaths = [ ];
          ttl = 1800;
          numUses = 10;
        }
        // t
      )
      (
        {
          "tofu-apply/cloudflare" = {
            attr = "approved_tofu_cloudflare";
            role = "approved-tofu-cloudflare";
            effects = [
              "default.tofu-apply-cloudflare"
              "tofu-apply-cloudflare"
            ];
            kvPaths = [
              "kv/data/tofu/cloudflare-full"
              "kv/data/tofu/state-rw"
              "kv/data/tofu/state-passphrase"
            ];
          };
          "switch-deploy/easysmart" = {
            attr = "approved_switch_easysmart";
            role = "approved-switch-easysmart";
            effects = [
              "default.deploy-easysmart"
              "deploy-easysmart"
            ];
            kvPaths = [
              "kv/data/switches/easysmart"
            ];
          };
          "switch-deploy/arista" = {
            attr = "approved_switch_arista";
            role = "approved-switch-arista";
            effects = [
              "default.deploy-arista"
              "deploy-arista"
            ];
            kvPaths = [ ];
            # One 10-minute certificate the switch maps to its `nixbot` user
            # (../../ci/deploy-ca.nix); nothing stored.
            signPaths = [ "${deployCa.mount}/sign/${deployCa.aristaRole}" ];
          };
        }
        // builtins.listToAttrs (
          map (h: {
            name = "host-deploy/${h}";
            value = {
              attr = "approved_host_${h}";
              role = "approved-host-${h}";
              effects = [
                "default.deploy-${h}"
                "deploy-${h}"
              ];
              kvPaths = [ ];
              signPaths = [ "${deployCa.mount}/sign/${deployCa.approvedPrincipal h}" ];
              ttl = 3600;
              numUses = 30;
            };
          }) deployCa.approvedHosts
        )
      );

  # Every host herdr has a `<host>-ops` alias for (services/herdr/_guest.nix).
  sshHosts = [
    "greennet"
  ]
  ++ map (h: h.hostname) (
    ipam.networks.shamrock-internet.statics
    ++ ipam.networks.shamrock-power.peers
    ++ ipam.networks.shamrock-power.members
  )
  ++ builtins.attrNames ipam.cloud;
in
{
  den.aspects.grants.k8s =
    { pkgs, nix-snapshotter, ... }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      grants = pkgs.buildGoModule {
        pname = "grants";
        version = "0.1.0";
        src = ./_grants;
        vendorHash = "sha256-hyqGrCNFYx0+4xRDBY30TtUroHBBdFUcB/1UdgRCqDI=";
        env.CGO_ENABLED = "0";
        meta.mainProgram = "grants";
      };

      image = buildNixImage {
        name = app;
        config = {
          entrypoint = [ (pkgs.lib.getExe grants) ];
          # OpenBao's Let's Encrypt certificate.
          env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
        };
      };

      labels.app = app;
      uid = 65532;
    in
    {
      # The operator's logins: a public client (no secret to copy anywhere),
      # whose access tokens also name OpenBao for the operator-grants role.
      shamrock.keycloak.webClients.${app} = {
        name = "Agent grants";
        redirectUris = [ "https://${publicName}/auth/callback" ];
        public = true;
        audiences = [ "openbao" ];
      };
      # herdr's access tokens name this service, which checks for it.
      shamrock.keycloak.workloads.herdr.audiences = [ app ];

      applications.${app} = {
        inherit namespace;
        createNamespace = true;
        resources = {
          namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

          serviceAccounts.${app}.automountServiceAccountToken = false;
          serviceAccounts.${k8sServiceAccount}.automountServiceAccountToken = false;

          # What a Kubernetes grant is.
          clusterRoleBindings."grants-${k8sServiceAccount}" = {
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "ClusterRole";
              name = "cluster-admin";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = k8sServiceAccount;
                inherit namespace;
              }
            ];
          };
          # OpenBao's kubernetes engine: tokens for that one account.
          roles.openbao-token-request.rules = [
            {
              apiGroups = [ "" ];
              resources = [ "serviceaccounts/token" ];
              resourceNames = [ k8sServiceAccount ];
              verbs = [ "create" ];
            }
            {
              apiGroups = [ "" ];
              resources = [ "serviceaccounts" ];
              resourceNames = [ k8sServiceAccount ];
              verbs = [ "get" ];
            }
          ];
          roleBindings.openbao-token-request = {
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "Role";
              name = "openbao-token-request";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = "openbao";
                namespace = "openbao";
              }
            ];
          };

          deployments.${app}.spec = {
            # State is in memory: one, and replaced, not overlapped.
            replicas = 1;
            strategy.type = "Recreate";
            selector.matchLabels = labels;
            template = {
              metadata.labels = labels;
              spec = {
                serviceAccountName = app;
                automountServiceAccountToken = false;
                securityContext = {
                  runAsNonRoot = true;
                  runAsUser = uid;
                  runAsGroup = uid;
                  seccompProfile.type = "RuntimeDefault";
                };
                containers = [
                  {
                    name = app;
                    image = "nix:0${image}";
                    imagePullPolicy = "IfNotPresent";
                    env = pkgs.lib.mapAttrsToList (name: value: { inherit name value; }) {
                      GRANTS_UI_LISTEN = ":${toString uiPort}";
                      GRANTS_API_LISTEN = ":${toString apiPort}";
                      GRANTS_PUBLIC_URL = "https://${publicName}";
                      GRANTS_REPO_URL = repoUrl;
                      GRANTS_ISSUER = wi.issuer;
                      GRANTS_KEYCLOAK_INTERNAL = wi.serviceUrl;
                      GRANTS_NIXBOT_ISSUER = nixbotIssuer;
                      GRANTS_NIXBOT_INTERNAL = nixbotInternal;
                      GRANTS_NIXBOT_SUBS = builtins.concatStringsSep "," nixbotSubs;
                      GRANTS_APPROVAL_RULES = builtins.toJSON (
                        builtins.mapAttrs (_: t: {
                          inherit (t) role effects ttl;
                        }) approvalTargets
                      );
                      GRANTS_CLIENT_ID = app;
                      GRANTS_OPERATOR_SUB = keys.operatorKeycloakSub;
                      GRANTS_REQUESTERS = "herdr";
                      GRANTS_MAX_AGE = "300";
                      GRANTS_BAO_ADDR = "https://${cluster.loadBalancers.addresses.openbao.name}";
                      GRANTS_BAO_AUTH_PATH = "keycloak";
                      GRANTS_BAO_ROLE = baoRole;
                      GRANTS_SSH_MOUNT = sshMount;
                      GRANTS_SSH_ROLE = sshRole;
                      GRANTS_SSH_HOSTS = builtins.concatStringsSep "," sshHosts;
                      GRANTS_SSH_PUBLIC_KEY = keys.herdrAgent;
                      GRANTS_K8S_CLUSTER = cluster.name;
                      GRANTS_K8S_MOUNT = k8sMount;
                      GRANTS_K8S_ROLE = k8sRole;
                      GRANTS_K8S_NAMESPACE = namespace;
                      GRANTS_DISCORD_WEBHOOK_FILE = "${discordDir}/webhook";
                    };
                    ports = [
                      {
                        name = "ui";
                        containerPort = uiPort;
                        protocol = "TCP";
                      }
                      {
                        name = "api";
                        containerPort = apiPort;
                        protocol = "TCP";
                      }
                    ];
                    readinessProbe.httpGet = {
                      path = "/healthz";
                      port = uiPort;
                    };
                    resources = {
                      requests = {
                        cpu = "5m";
                        memory = "16Mi";
                      };
                      limits.memory = "128Mi";
                    };
                    securityContext = {
                      allowPrivilegeEscalation = false;
                      capabilities.drop = [ "ALL" ];
                      readOnlyRootFilesystem = true;
                    };
                    volumeMounts = [
                      {
                        name = "discord";
                        mountPath = discordDir;
                        readOnly = true;
                      }
                    ];
                  }
                ];
                volumes = [
                  {
                    name = "discord";
                    secret = {
                      secretName = discordSecret;
                      optional = true;
                    };
                  }
                ];
              };
            };
          };

          services.${app}.spec = {
            selector = labels;
            ports = [
              {
                name = "ui";
                port = 80;
                targetPort = "ui";
              }
              {
                name = "api";
                port = apiPort;
                targetPort = "api";
              }
            ];
          };
        };

        # Only the UI port is routed.
        yamls = [
          (builtins.toJSON {
            apiVersion = "gateway.networking.k8s.io/v1";
            kind = "HTTPRoute";
            metadata = {
              name = app;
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
                      name = app;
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

  # ── OpenBao (the `openbao` stack, ../../tofu/openbao/): the SSH CA, the
  # kubernetes engine, and the role the operator's token logs into.
  den.aspects.grants-config.openbao = {
    resource.vault_mount.ssh_agent = {
      path = sshMount;
      type = "ssh";
      description = "SSH CA for the agents' Tier 2 grants (modules/kubernetes/apps/grants.nix)";
      max_lease_ttl_seconds = 43200;
    };
    resource.vault_ssh_secret_backend_ca.agent = {
      backend = "\${vault_mount.ssh_agent.path}";
      generate_signing_key = true;
      key_type = "ed25519";
    };
    resource.vault_ssh_secret_backend_role.agent_ops = {
      backend = "\${vault_mount.ssh_agent.path}";
      name = sshRole;
      key_type = "ca";
      allow_user_certificates = true;
      allow_host_certificates = false;
      # No globs in allowed_users (checked: `agent-ops-*` matches nothing).
      allowed_users = builtins.concatStringsSep "," (map (h: "agent-ops-${h}") sshHosts);
      allow_user_key_ids = true;
      allowed_extensions = "permit-pty";
      default_extensions = {
        permit-pty = "";
      };
      allowed_user_key_config = [
        {
          type = "ed25519";
          lengths = [ 0 ];
        }
      ];
      ttl = "1800";
      max_ttl = "43200";
      depends_on = [ "vault_ssh_secret_backend_ca.agent" ];
    };

    # In-cluster: OpenBao's own ServiceAccount token and CA.
    resource.vault_kubernetes_secret_backend.grants = {
      path = k8sMount;
      description = "Kubernetes grants for the agents (modules/kubernetes/apps/grants.nix)";
      kubernetes_host = "https://kubernetes.default.svc.cluster.local";
      disable_local_ca_jwt = false;
      max_lease_ttl_seconds = 43200;
    };
    resource.vault_kubernetes_secret_backend_role.agents_admin = {
      backend = "\${vault_kubernetes_secret_backend.grants.path}";
      name = k8sRole;
      allowed_kubernetes_namespaces = [ namespace ];
      service_account_name = k8sServiceAccount;
      token_default_ttl = 1800;
      token_max_ttl = 43200;
    };

    resource.vault_policy = {
      operator_grants = {
        name = baoRole;
        policy = ''
          path "${sshMount}/sign/${sshRole}" {
            capabilities = ["update"]
          }
          path "${k8sMount}/creds/${k8sRole}" {
            capabilities = ["update"]
          }
          path "auth/token/create/approved-*" {
            capabilities = ["create", "update"]
          }
          path "auth/token/revoke-self" {
            capabilities = ["update"]
          }
        '';
      };
    }
    // builtins.listToAttrs (
      map (t: {
        name = t.attr;
        value = {
          name = t.role;
          policy =
            builtins.concatStringsSep "\n" (
              map (p: ''
                path "${p}" {
                  capabilities = ["read"]
                }
              '') t.kvPaths
              ++ map (p: ''
                path "${p}" {
                  capabilities = ["update"]
                }
              '') t.signPaths
            )
            + ''
              path "auth/token/revoke-self" {
                capabilities = ["update"]
              }
            '';
        };
      }) (builtins.attrValues approvalTargets)
    );

    resource.vault_token_auth_backend_role = builtins.listToAttrs (
      map (t: {
        name = t.attr;
        value = {
          role_name = t.role;
          allowed_policies = [ "\${vault_policy.${t.attr}.name}" ];
          orphan = true;
          renewable = false;
          token_explicit_max_ttl = t.ttl;
          token_num_uses = t.numUses;
          token_no_default_policy = true;
        };
      }) (builtins.attrValues approvalTargets)
    );

    resource.vault_jwt_auth_backend_role.operator_grants = {
      backend = "\${vault_jwt_auth_backend.keycloak.path}";
      role_name = baoRole;
      role_type = "jwt";
      user_claim = "sub";
      bound_audiences = [ "openbao" ];
      bound_claims = {
        sub = keys.operatorKeycloakSub;
        azp = app;
      };
      token_policies = [ "\${vault_policy.operator_grants.name}" ];
      token_no_default_policy = true;
      token_ttl = 120;
      token_max_ttl = 120;
    };
  };

  den.schema.flake.includes = [ den.aspects.grants-config ];

  # ── Hosts: every node (../../aspects/hellebore-node.nix) writes the Discord
  # webhook's Secret from sops, once it is there.
  den.aspects.grants-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
    in
    {
      options.shamrock.kubernetes.grants.discordWebhook = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give the grants service its Discord webhook URL from sops (`grants/discord-webhook` in the cluster's secrets file). Turn on once it is there.";
      };

      config = lib.mkIf cfg.grants.discordWebhook {
        sops.secrets."grants/discord-webhook" = {
          sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
        };
        shamrock.kubernetes.bootstrapSecrets."${namespace}/${discordSecret}".files.webhook =
          config.sops.secrets."grants/discord-webhook".path;
      };
    };

  # ── Cloudflare: the public name on the hellebore tunnel, behind Access with
  # the operator policy (greennet includes this, like every cluster app's).
  den.aspects.grants-public.cloudflare =
    let
      keycloak = "\${cloudflare_zero_trust_access_identity_provider.idp_keycloak.id}";
    in
    {
      resource.cloudflare_dns_record.shamrock_systems_grants_cname = {
        zone_id = cloudflare.zones."shamrock.systems";
        name = publicName;
        type = "CNAME";
        content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      resource.cloudflare_zero_trust_access_application.grants = {
        account_id = cloudflare.account;
        name = "Agent grants";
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
    };
}
