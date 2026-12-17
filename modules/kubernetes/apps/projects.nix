# Shamrock Projects (`https://project.shamrock.systems`): Kanban project
# management, write-gated RBAC with STS virtual assumed roles, Streamable
# HTTP MCP server, herdr session queue & hybrid scheduler, and Discord
# bot interface.
#
#   outside -> Cloudflare -> hellebore tunnel -> Istio Gateway
#     -> HTTPRoute (project.shamrock.systems) -> projects:8080 (Go + SolidJS)
#   herdr / pods -> projects.projects.svc:8081 (/v1/sts/assume, /mcp, /v1/runner/*)
#
# Discord model (INFRA-22): one board channel per project, a text channel
# named after the project slug in the active category, carries project-level
# posts (orchestrator summaries, epic posts prefixed [epic <slug>], runs with
# no ticket). Each ticket gets one bare public thread in its project's board
# channel (no starter message; 7-day auto-archive), and a ticket's posts go
# only to that thread. There is no fallback between destinations. Closed
# tickets (done/wontfix) archive and lock their thread; reopening unarchives
# and unlocks it. Legacy per-ticket and per-epic channels are left unmanaged
# in state 'legacy' for the operator to delete by hand; the bot never moves
# or deletes channels, and the old graveyard config is gone.
#
# Three parts:
#   projects         (k8s, Argo CD) Go + embedded SolidJS deployment, CNPG
#                    projects-db (3 instances, ceph-block), AuthorizationPolicy,
#                    Keycloak confidential webClient + Kyverno GeneratingPolicy
#                    syncing keycloak/keycloak-client-web-projects-secret into
#                    projects/, HTTPRoute, and isolated cve-scanner CronJob.
#   projects-node    (nixos, every node) optional Discord bot token from sops
#                    (`projects/discord-bot-token` -> projects/projects-discord)
#                    behind shamrock.kubernetes.projects.discordBot; optional
#                    GitHub webhook secret (`projects/github-webhook-secret` ->
#                    projects/projects-github-webhook) behind
#                    shamrock.kubernetes.projects.githubWebhook.
#   projects-public  (greennet, cloudflare) proxied CNAME on the hellebore
#                    tunnel (./cloudflared.nix).
#
# GitHub webhook (INFRA-37-E): POST https://project.shamrock.systems/webhooks/github
# on the UI listener accepts pull_request, pull_request_review, check_run,
# check_suite, issue_comment and push deliveries, verifies X-Hub-Signature-256
# against the secret and records normalized github.* events. It is off until
# the operator, in this order:
#   1. Generates a secret (e.g. `openssl rand -hex 32`, no trailing newline)
#      and writes it to secrets/clusters/hellebore.yaml as
#      `projects/github-webhook-secret` (a plain YAML string, not a `|` block,
#      so GitHub and the mounted file sign/verify the same bytes).
#   2. Turns on shamrock.kubernetes.projects.githubWebhook = true on the
#      hellebore nodes (../../aspects/hellebore-node.nix).
#   3. Creates the repository webhook on ShamrockSystems/infrastructure:
#      Payload URL https://project.shamrock.systems/webhooks/github,
#      Content type application/json, Secret = the same value, and events
#      pull_request, pull_request_review, check_run, check_suite,
#      issue_comment, push.
#   4. After the deploy, confirms the webhook's ping delivery returned 202 and
#      a test event appears in GET /api/v1/events or list_events.
# The secret is never in env, logs or events: the pod mounts it read-only at
# /run/projects-github/webhook-secret and only its path is in
# PROJECTS_GITHUB_WEBHOOK_SECRET_FILE. While it is absent the endpoint is 404.
{
  cloudflare,
  keys,
  secrets,
  ...
}:
let
  namespace = "projects";
  app = "projects";
  publicName = "project.shamrock.systems";
  wi = import ./_workload-identity.nix;
  monitoring = import ./_monitoring.nix;

  uiPort = 8080;
  apiPort = 8081;

  oidcSecretName = "keycloak-client-web-projects-secret";
  oidcDir = "/run/oidc";
  discordSecret = "projects-discord";
  discordDir = "/run/projects-discord";
  githubSecret = "projects-github-webhook";
  githubDir = "/run/projects-github";

  postgresImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f";

  # Non-secret Discord identifiers provided by the operator (2026-12-16).
  # The bot's Discord role needs these permissions (INFRA-22): Create Public
  # Threads and Send Messages in Threads (bare ticket threads), Manage Threads
  # (archive/lock closed tickets and reopen them, rename on title edits),
  # Manage Webhooks (one shamrock-projects webhook per board channel, used
  # for both board posts and thread posts) and Manage Channels (create the
  # board channel in activeCategoryId and make an archived project's board
  # read-only).
  discordConfig = {
    appId = "1582674648691114139";
    publicKey = "161fa32ea87e709a6fbd9a94a16b2bc6d35d2aea5c851e93ea7dbfe69ae60d96";
    guildId = "1090406981153591307";
    activeCategoryId = "1582630696546082856";
    operatorRoleId = "1582681391366152343";
  };

  # The models dispatched runs may use, strongest first, and how to choose
  # among them (internal/catalog). Prompts and agents ask for a tier, never
  # a model, so this is the one place to change when a model is replaced.
  # These are defaults: the policy knobs and each model's tier and
  # max_concurrent can be overridden live from the database (catalog
  # overrides, migration 009), and an override wins over the value here.
  # Ranking and preferences are the operator's (2026-12-16): use the
  # strongest model with budget, keep trivial work on DeepSeek (plenty of
  # OpenCode Go quota, as long as Go's other models aren't used) or the
  # free local Qwen, and orchestrate with DeepSeek.
  #   quota: the provider whose subscription the runner probes for it
  #          (internal/usage); none for local models.
  #   max_concurrent: Hydrogen is held to one at a time: the antigravity
  #          bridge warns that automation beyond one person's normal use
  #          risks the account. Flash Next is Strata's single request lane.
  #   Tier 3 has two fallbacks after Hydrogen, in the order dispatch tries
  #   them (2026-12-17): deepseek-max (Go's DeepSeek at max thinking), then
  #   opus-medium (Opus at medium thinking). The two Opus entries keep
  #   their own concurrency caps for now; they don't share one.
  modelCatalog = {
    models = [
      {
        id = "opus";
        label = "Claude Opus 5.5 · high";
        tier = 4;
        backend = "pi:claude-bridge/claude-opus-5-5:high";
        quota = "claude";
        max_concurrent = 2;
        notes = "Claude Pro, through Claude Code's login";
      }
      {
        id = "hydrogen";
        label = "Gemini 4 Hydrogen · high";
        tier = 3;
        backend = "pi:antigravity/gemini-4-hydrogen:high";
        quota = "antigravity";
        max_concurrent = 1;
        notes = "Google AI Pro, through agy's login";
      }
      {
        id = "deepseek-max";
        label = "DeepSeek V4.1 Flash · max";
        tier = 3;
        backend = "go:deepseek-v4.1-flash:max";
        quota = "opencode-go";
        max_concurrent = 6;
        notes = "OpenCode Go, max thinking";
      }
      {
        id = "opus-medium";
        label = "Claude Opus 5.5 · medium";
        tier = 3;
        backend = "pi:claude-bridge/claude-opus-5-5:medium";
        quota = "claude";
        max_concurrent = 2;
        notes = "Claude Pro, through Claude Code's login";
      }
      {
        id = "deepseek";
        label = "DeepSeek V4.1 Flash · high";
        tier = 2;
        backend = "go:deepseek-v4.1-flash:high";
        quota = "opencode-go";
        max_concurrent = 6;
        notes = "OpenCode Go";
      }
      {
        id = "flash-next";
        label = "Qwen3.8 Flash Next · high";
        tier = 1;
        backend = "qwen:high";
        max_concurrent = 1;
        notes = "local: Strata on dandelion0's P40s, one request at a time, free";
      }
    ];
    tiers = {
      "4" = "strong";
      "3" = "high-mid";
      "2" = "mid";
      "1" = "low-mid";
    };
    policy = {
      orchestrator = "deepseek";
      reviewer_min_tier = 3;
      trivial_max_tier = 2;
      # Stop handing a provider work at this much of its 5-hour window, and
      # keep its weekly and monthly use within this much of the window's
      # elapsed share.
      reserve_5h_pct = 95;
      pace_slack_pct = 10;
    };
  };

  principal = ns: sa: "cluster.local/ns/${ns}/sa/${sa}";
in
{
  den.aspects.projects.k8s =
    {
      cluster,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      projectsPkg = import ./_projects/package.nix {
        inherit pkgs;
        withFrontend = true;
      };

      image = buildNixImage {
        name = app;
        config = {
          entrypoint = [ "${pkgs.lib.getExe projectsPkg}" ];
          env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
        };
      };

      cveScannerScript = pkgs.writeShellApplication {
        name = "projects-cve-scan";
        runtimeInputs = [
          pkgs.curl
          pkgs.jq
          pkgs.coreutils
        ];
        text = ''
          set -euo pipefail
          API="http://${app}.${namespace}.svc.cluster.local:${toString apiPort}"

          kc_tok="$(curl -fsS --max-time 20 "${wi.tokenUrl}" \
            --data-urlencode grant_type=client_credentials \
            --data-urlencode client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
            --data-urlencode "client_assertion@${wi.tokenPath}" \
            | jq -er .access_token)"

          sts_tok="$(jq -nc '{role:"cve-triage",projects:["infrastructure"],session_ref:"cron:cve-scanner",ttl:"30m"}' \
            | curl -fsS --max-time 20 -X POST -H "Authorization: Bearer $kc_tok" -H 'Content-Type: application/json' --data @- "$API/v1/sts/assume" \
            | jq -er .token)"

          mcp_call() {
            local name=$1 args=$2
            jq -nc --arg n "$name" --argjson a "$args" \
              '{jsonrpc:"2.0",id:1,method:"tools/call",params:{name:$n,arguments:$a}}' \
              | curl -fsS --max-time 30 -X POST \
                  -H "Authorization: Bearer $sts_tok" \
                  -H 'Content-Type: application/json' \
                  -H 'Accept: application/json, text/event-stream' \
                  --data @- "$API/mcp" \
              | jq -er '.result.content[0].text | fromjson'
          }

          existing="$(mcp_call search_tickets '{"project":"infrastructure","label":"cve"}')"

          advisories="$(curl -fsS --max-time 30 \
            -H 'Accept: application/vnd.github+json' \
            'https://api.github.com/advisories?severity=critical,high&per_page=25')"

          # Filter advisories mentioning core estate components.
          echo "$advisories" | jq -c '.[] | select(.summary + " " + (.description // "") | test("keycloak|istio|cilium|kyverno|kubernetes|openbao|kubevirt|cloudnative-pg|postgresql|golang|containerd"; "i"))' \
          | while IFS= read -r adv; do
              ghsa="$(jq -r '.ghsa_id' <<<"$adv")"
              cve="$(jq -r '.cve_id // empty' <<<"$adv")"
              id="''${cve:-$ghsa}"
              summary="$(jq -r '.summary' <<<"$adv")"
              sev="$(jq -r '.severity' <<<"$adv")"
              url="$(jq -r '.html_url' <<<"$adv")"

              if echo "$existing" | jq -e --arg id "$id" 'any(.[]; (.title | contains($id)) or (.body_md | contains($id)))' >/dev/null; then
                continue
              fi

              prio="high"
              [ "$sev" = "critical" ] && prio="urgent"
              body="Automated CVE scan match for **$id** ($ghsa, severity: $sev).\n\nSource: $url\n\n$summary"
              args="$(jq -nc --arg t "[$id] $summary" --arg b "$body" --arg p "$prio" \
                '{project:"infrastructure",title:($t[0:140]),body_md:$b,status:"triage",priority:$p,labels:["cve","security"]}')"
              mcp_call create_ticket "$args" >/dev/null
              echo "created CVE ticket for $id"
            done
        '';
      };

      cveImage = buildNixImage {
        name = "projects-cve-scanner";
        config = {
          entrypoint = [ (pkgs.lib.getExe cveScannerScript) ];
          env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
        };
      };

      labels.app = app;
      uid = 65532;
    in
    {
      # Confidential OIDC PKCE web client; Kyverno clones its generated Secret
      # (`keycloak/keycloak-client-web-projects-secret`) into `projects`.
      shamrock.keycloak.webClients.${app} = {
        name = "Shamrock Projects";
        redirectUris = [ "https://${publicName}/auth/callback" ];
        public = false;
      };

      shamrock.keycloak.workloads.herdr.audiences = [ app ];
      shamrock.keycloak.workloads.cve-scanner = {
        inherit namespace;
        serviceAccount = "cve-scanner";
        audiences = [ app ];
      };

      applications.${app} = {
        inherit namespace;
        createNamespace = true;
        syncPolicy.retry = {
          limit = 10;
          backoff = {
            duration = "15s";
            factor = 2;
            maxDuration = "5m";
          };
        };

        resources = {
          namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

          serviceAccounts.${app}.automountServiceAccountToken = false;
          serviceAccounts.cve-scanner.automountServiceAccountToken = false;

          deployments.${app}.spec = {
            # Single replica while Discord gateway runs in-process.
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
                    args = [ "serve" ];
                    env = [
                      {
                        name = "DATABASE_URL";
                        valueFrom.secretKeyRef = {
                          name = "projects-db-app";
                          key = "uri";
                        };
                      }
                    ]
                    ++ pkgs.lib.mapAttrsToList (name: value: { inherit name value; }) {
                      PROJECTS_UI_LISTEN = ":${toString uiPort}";
                      PROJECTS_API_LISTEN = ":${toString apiPort}";
                      PROJECTS_PUBLIC_URL = "https://${publicName}";
                      PROJECTS_ISSUER = wi.issuer;
                      PROJECTS_KEYCLOAK_INTERNAL = wi.serviceUrl;
                      PROJECTS_CLIENT_ID = app;
                      PROJECTS_CLIENT_SECRET_FILE = "${oidcDir}/clientSecret";
                      PROJECTS_OPERATOR_SUB = keys.operatorKeycloakSub;
                      PROJECTS_DISCORD_BOT_TOKEN_FILE = "${discordDir}/bot-token";
                      PROJECTS_DISCORD_APP_ID = discordConfig.appId;
                      PROJECTS_DISCORD_GUILD_ID = discordConfig.guildId;
                      PROJECTS_DISCORD_ACTIVE_CATEGORY_ID = discordConfig.activeCategoryId;
                      PROJECTS_DISCORD_OPERATOR_ROLE_ID = discordConfig.operatorRoleId;
                      PROJECTS_DISCORD_OPERATOR_IDS = keys.operatorDiscordId or "";
                      PROJECTS_GITHUB_WEBHOOK_SECRET_FILE = "${githubDir}/webhook-secret";
                      PROJECTS_GITHUB_OPERATOR_LOGIN = keys.operatorGithubLogin or "";
                      PROJECTS_MODEL_CATALOG = builtins.toJSON modelCatalog;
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
                    livenessProbe.httpGet = {
                      path = "/healthz";
                      port = uiPort;
                    };
                    resources = {
                      requests = {
                        cpu = "20m";
                        memory = "64Mi";
                      };
                      limits.memory = "512Mi";
                    };
                    securityContext = {
                      allowPrivilegeEscalation = false;
                      capabilities.drop = [ "ALL" ];
                      readOnlyRootFilesystem = true;
                    };
                    volumeMounts = [
                      {
                        name = "oidc";
                        mountPath = oidcDir;
                        readOnly = true;
                      }
                      {
                        name = "discord";
                        mountPath = discordDir;
                        readOnly = true;
                      }
                      {
                        name = "github-webhook";
                        mountPath = githubDir;
                        readOnly = true;
                      }
                    ];
                  }
                ];
                volumes = [
                  {
                    name = "oidc";
                    secret = {
                      secretName = oidcSecretName;
                      optional = true;
                    };
                  }
                  {
                    name = "discord";
                    secret = {
                      secretName = discordSecret;
                      optional = true;
                    };
                  }
                  {
                    name = "github-webhook";
                    secret = {
                      secretName = githubSecret;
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

          cronJobs.cve-scanner.spec = {
            schedule = "0 8 * * *";
            concurrencyPolicy = "Forbid";
            successfulJobsHistoryLimit = 3;
            failedJobsHistoryLimit = 3;
            jobTemplate.spec.template.spec = {
              serviceAccountName = "cve-scanner";
              automountServiceAccountToken = false;
              restartPolicy = "OnFailure";
              securityContext = {
                runAsNonRoot = true;
                runAsUser = uid;
                runAsGroup = uid;
                seccompProfile.type = "RuntimeDefault";
              };
              containers = [
                {
                  name = "cve-scanner";
                  image = "nix:0${cveImage}";
                  imagePullPolicy = "IfNotPresent";
                  volumeMounts = [ wi.volumeMount ];
                  securityContext = {
                    allowPrivilegeEscalation = false;
                    capabilities.drop = [ "ALL" ];
                    readOnlyRootFilesystem = true;
                  };
                  resources = {
                    requests = {
                      cpu = "10m";
                      memory = "32Mi";
                    };
                    limits.memory = "128Mi";
                  };
                }
              ];
              volumes = [ wi.volume ];
            };
          };
        };

        yamls = map builtins.toJSON [
          {
            apiVersion = "postgresql.cnpg.io/v1";
            kind = "Cluster";
            metadata = {
              name = "projects-db";
              inherit namespace;
            };
            spec = {
              instances = 3;
              imageName = postgresImage;
              smartShutdownTimeout = 15;
              bootstrap.initdb = {
                database = app;
                owner = app;
              };
              storage = {
                size = "10Gi";
                storageClass = "ceph-block";
              };
              resources = {
                requests = {
                  cpu = "50m";
                  memory = "256Mi";
                };
                limits.memory = "1Gi";
              };
            };
          }
          # 5432 only from projects and the instances; the instance manager
          # only from the CNPG operator and the instances; instance metrics
          # (9187) only from VMAgent (./_monitoring.nix).
          {
            apiVersion = "security.istio.io/v1";
            kind = "AuthorizationPolicy";
            metadata = {
              name = "projects-db";
              inherit namespace;
            };
            spec = {
              selector.matchLabels."cnpg.io/cluster" = "projects-db";
              action = "ALLOW";
              rules = [
                {
                  from = [
                    {
                      source.principals = [
                        (principal namespace app)
                        (principal namespace "projects-db")
                      ];
                    }
                  ];
                  to = [ { operation.ports = [ "5432" ]; } ];
                }
                {
                  from = [
                    {
                      source.principals = [
                        (principal "cnpg-system" "cnpg")
                        (principal namespace "projects-db")
                      ];
                    }
                  ];
                  to = [ { operation.ports = [ "8000" ]; } ];
                }
                (monitoring.allowVmagent cluster [ 9187 ])
              ];
            };
          }
          (monitoring.cnpgPodMonitor {
            name = "projects-db";
            inherit namespace;
          })
          # Scoped RBAC for Kyverno background-controller to clone only this
          # Keycloak web client's generated secret into `projects`.
          {
            apiVersion = "rbac.authorization.k8s.io/v1";
            kind = "Role";
            metadata = {
              name = "kyverno-sync-projects-oidc-src";
              namespace = wi.namespace;
            };
            rules = [
              {
                apiGroups = [ "" ];
                resources = [ "secrets" ];
                resourceNames = [ oidcSecretName ];
                verbs = [ "get" ];
              }
            ];
          }
          {
            apiVersion = "rbac.authorization.k8s.io/v1";
            kind = "RoleBinding";
            metadata = {
              name = "kyverno-sync-projects-oidc-src";
              namespace = wi.namespace;
            };
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "Role";
              name = "kyverno-sync-projects-oidc-src";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = "kyverno-background-controller";
                namespace = "kyverno";
              }
            ];
          }
          {
            apiVersion = "rbac.authorization.k8s.io/v1";
            kind = "Role";
            metadata = {
              name = "kyverno-sync-projects-oidc-dst";
              inherit namespace;
            };
            rules = [
              {
                apiGroups = [ "" ];
                resources = [ "secrets" ];
                resourceNames = [ oidcSecretName ];
                verbs = [
                  "get"
                  "update"
                  "patch"
                  "delete"
                ];
              }
              {
                apiGroups = [ "" ];
                resources = [ "secrets" ];
                verbs = [ "create" ];
              }
            ];
          }
          {
            apiVersion = "rbac.authorization.k8s.io/v1";
            kind = "RoleBinding";
            metadata = {
              name = "kyverno-sync-projects-oidc-dst";
              inherit namespace;
            };
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "Role";
              name = "kyverno-sync-projects-oidc-dst";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = "kyverno-background-controller";
                namespace = "kyverno";
              }
            ];
          }
          {
            apiVersion = "policies.kyverno.io/v1";
            kind = "GeneratingPolicy";
            metadata = {
              name = "sync-projects-oidc-secret";
              annotations = {
                "argocd.argoproj.io/sync-wave" = "1";
                "argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
              };
            };
            spec = {
              evaluation = {
                generateExisting.enabled = true;
                synchronize.enabled = true;
              };
              matchConstraints.resourceRules = [
                {
                  apiGroups = [ "" ];
                  apiVersions = [ "v1" ];
                  operations = [
                    "CREATE"
                    "UPDATE"
                  ];
                  resources = [ "secrets" ];
                  resourceNames = [ oidcSecretName ];
                }
              ];
              matchConditions = [
                {
                  name = "only-keycloak-namespace";
                  expression = "object.metadata.namespace == '${wi.namespace}'";
                }
              ];
              generate = [
                {
                  expression = ''generator.Apply("${namespace}", [object])'';
                }
              ];
            };
          }
          {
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
          }
        ];
      };
    };

  # ── Nodes: optional sops secrets -> Secrets projects/projects-discord and
  # projects/projects-github-webhook
  den.aspects.projects-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
    in
    {
      options.shamrock.kubernetes.projects.discordBot = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give the projects service its Discord bot token from sops (`projects/discord-bot-token` in the cluster's secrets file). Turn on once it is there.";
      };
      options.shamrock.kubernetes.projects.githubWebhook = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give the projects service its GitHub webhook secret from sops (`projects/github-webhook-secret` in the cluster's secrets file). Turn on once it is there.";
      };

      config = lib.mkMerge [
        (lib.mkIf cfg.projects.discordBot {
          sops.secrets."projects/discord-bot-token" = {
            sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
          };
          shamrock.kubernetes.bootstrapSecrets."${namespace}/${discordSecret}".files.bot-token =
            config.sops.secrets."projects/discord-bot-token".path;
        })
        (lib.mkIf cfg.projects.githubWebhook {
          sops.secrets."projects/github-webhook-secret" = {
            sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
          };
          shamrock.kubernetes.bootstrapSecrets."${namespace}/${githubSecret}".files.webhook-secret =
            config.sops.secrets."projects/github-webhook-secret".path;
        })
      ];
    };

  # ── Cloudflare: public UI hostname on the hellebore tunnel.
  # Kept open at Cloudflare (no single-operator Access policy) so Keycloak
  # passkeys + app-level RBAC can admit non-operator users/swarms when added.
  den.aspects.projects-public.cloudflare.resource.cloudflare_dns_record.shamrock_systems_project_cname =
    {
      zone_id = cloudflare.zones."shamrock.systems";
      name = publicName;
      type = "CNAME";
      content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
      proxied = true;
      ttl = 1;
    };
}
