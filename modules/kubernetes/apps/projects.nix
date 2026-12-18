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
# Thread meta message (INFRA-96-G): every newly created ticket thread starts
# with a system message posted as the bot "Shamrock Projects" (author_display,
# source and assumed_role 'system', no ping) before any user post, recorded
# in channel_messages with its Discord id in channel_bindings.meta_message_id
# (migration 029). It links the ticket's Projects URL (/t/KEY), a
# `status: ... · priority: ...` line, and compact Projects links for the
# ticket's parent, subtasks, blocked-by and blocks, adding each related
# ticket's Discord thread URL when it has an active thread binding. The meta
# is not rewritten when links change later (the Projects URL is live); a
# recreated binding posts a fresh one. Existing threads are never backfilled
# (operator decision 2026-12-17). Subtasks are ordinary tickets and get their
# own thread in the project's board channel through the same flow (no nested
# threads, no new Discord permission; posting uses the existing board
# webhook).
#
# Subtasks and blocking dependencies (INFRA-96): a ticket may link to a parent
# (parent_key, one parent, same project) and to hard-blocking dependencies
# (depends_on / add_dependency). Subtasks are ordinary tickets with their own
# key, branch and thread. Only done/wontfix blockers resolve; an in-flight
# blocker still blocks, and the store refuses dispatch and forward transitions
# (ready/in_progress/in_review/done) while unfinished blockers exist. The
# orchestrator brief surfaces a dependency_blocked list with parent_key,
# subtask progress (subtask_total/subtask_done) and blocked_by entries
# (key/title/status/in_flight), and the orchestrator/worker prompts teach the
# split via create_ticket with parent_key and depends_on, leaving blocked
# tickets alone, and both dispatch shapes for a parent: a parent bundle (one
# run on the parent working its subtasks as one work package in the parent's
# existing worktree/branch, updating subtask statuses via MCP) or individual
# dispatch per subtask (per-subtask branches and PRs).
#
# Three parts:
#   projects         (k8s, Argo CD) Go + embedded SolidJS deployment, CNPG
#                    projects-db (3 instances, ceph-block), AuthorizationPolicy,
#                    Keycloak confidential webClient + Kyverno GeneratingPolicy
#                    syncing keycloak/keycloak-client-web-projects-secret into
#                    projects/, and HTTPRoute.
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
#
# Failed GitHub webhook delivery recovery (INFRA-93): the Projects server
# keeps recovery state in Postgres (`github_webhook_scans` and
# `github_webhook_deliveries`: scan watermark, cached hook id, attempt counts,
# backoff, redelivery marker and 30-day pruning of terminal rows) and serves
# authenticated runner endpoints that return scan targets and
# server-scheduled redeliveries. The herdr runner
# (../../aspects/services/herdr/_guest.nix) is the only side with a GitHub
# credential: it discovers this repository's webhook by exact payload URL,
# lists deliveries and redelivers failed ones through `gh` as the Shamrock
# Agents app. That app needs repository Webhooks read/write, granted by the
# operator on 2026-12-17 (and deliberately still no checks, statuses,
# workflows or administration). Redeliveries are re-signed by GitHub and
# recorded with `data.reconciled=true` when the server scheduled them (an
# event already recorded before a timeout stays `reconciled=false` and is not
# duplicated). Merged `pull_request.closed` is closed only through this
# signed/recovered flow with the original payload (`merge_sha`, `actor`,
# `data.reconciled=true`); the worktree sweep no longer closes merged tickets,
# the legacy `/v1/runner/tickets/{key}/merged` route is retired, and
# `runner-reconciled:<prURL>` synthetic events are historical only. The
# reconciler never reads the webhook secret: the server only mounts its path
# for signature verification, and the runner decodes only hook id, active
# flag, events and config URL, never `config.secret`.
#
# Merge-queue auto-merge arming (INFRA-126, part C of INFRA-122): once the
# agent reviewer approves a PR, the herdr runner enables auto-merge (merge
# commit) pinned to the reviewed head, so the operator's approval queues it.
# The Projects server returns the arm targets and records the arm; the runner
# calls only enablePullRequestAutoMerge, and only when GitHub says the merge
# queue is enabled and there is no autoMergeRequest yet. It never merges,
# enqueues, approves or uses admin. The switch is
# shamrock.kubernetes.projects.armAutoMerge (PROJECTS_ARM_AUTO_MERGE, default
# off): arming while allow_auto_merge is on but no merge queue/ruleset exists
# would merge PRs directly once checks pass, so it was left off until
# INFRA-121's merge queue and protected ruleset were applied. The operator
# turned arming on 2026-12-18 (INFRA-128), after that ruleset was live, by
# setting the option true in the k8s aspect below, so the deployed pod runs
# with PROJECTS_ARM_AUTO_MERGE=on; with it off the server returns no arm
# targets and the runner makes no GitHub mutation. Remaining stale-approval
# gap: the main ruleset keeps dismiss_stale_reviews_on_push=false, so a push
# after the operator approved does not dismiss the old approval; the operator
# deferred changing that.
#
# Main CI state (INFRA-134, INFRA-71-B): Projects derives each project's
# base-branch CI state from the push, check_run and check_suite webhooks
# alone; it makes no GitHub call, holds no Checks permission and runs no
# probe. internal/ci applies each event in the webhook's own transaction
# (event row, ci_status/ci_heads/ci_check_runs/ci_failures rows from
# migration 032, and any derived event commit together; a duplicate
# delivery GUID never reapplies) and a 60s ticker, row-locked under the
# events advisory lock so replicas are safe, confirms failures and applies
# the stuck rules. Only runs of the Shamrock CI app count
# (PROJECTS_CI_APP_ID = keys.shamrockCiGithubAppId, the same id nixbot.nix
# uses), on the base branch, its merge-queue branches, or a sha pushed to
# it: main's head is the merge-queue commit, whose eval/build finished on
# the queue branch before the fast-forward. States are running, green,
# failing (eval/build), effects_failing (every effect failure, a denied
# grants approval included: check output never enters events), stuck
# (no check 15m after the push, eval/build unfinished 30m after it, or
# effects unfinished 1h after the build went green) and unknown (no push
# seen since deploy; no backfill). A failure counts only after 10m (a rerun
# that goes green first is never reported). ci.main.changed (source
# projects, subject owner/repo) is emitted only when the state or the
# fingerprint set (ci:<owner/repo>:<branch>:<kind>:<name>) changes, with
# from/to, why, head, red_since, last green, first bad sha and its merged PR
# and ticket when known. Thresholds: on the 48 main heads in the event log
# (2026-12-17/18) eval/build finished within 1 minute and effects within 6
# minutes of the push; a grants approval wait can hold an effect for most
# of an hour, hence 1h. INFRA-136 surfaces the state: the orchestrator brief
# carries a ci section (confirmed failures with covered_by from open/recent
# wontfix ci-main tickets; running/provisional failures only as why), the
# reactive trigger wakes a pass on canonical transitions into failing,
# effects_failing, stuck or green-from-non-green (raw push/check events never
# trigger passes), the agenda renders a compact ci.main.changed line, and
# get_ticket shows a read-only derived ci section for ci-main tickets. The
# server posts minimal state notes to open ci-main ticket threads on those
# transitions (new failure joining the set, cleared/green please-close,
# stuck, effects_failing with a possible grants failure), tied to the
# state-change event and posting internal system messages so it cannot wake
# another pass.
# INFRA-138 teaches DefaultOrchestratorPrompt to act on it (one ci-main
# ticket per pass for uncovered items, pages only for stuck/effects_failing,
# eval/build fixes dispatched PR-only at tier_min 3); docs/workflows.md has
# the details.
#
# Webhook health and CI freshness (INFRA-137): on every webhook recovery scan
# the herdr runner re-reads the repository hook's active flag and event names
# (never config.secret, payloads or headers) and reports them with the
# delivery report. The server flags a hook missing any required event (push,
# check_run, check_suite) in github_webhook_scans and ci_status.unknown_reason
# (preserved by the reducer across events/ticks), logs the transition once,
# and posts one project note per unhealthy episode (the notified marker
# resets on recovery). brief.ci also carries last_event_at,
# last_event_age_min, stale and stale_warning when no GitHub CI webhook event
# (push/check_run/check_suite) has been recorded for the project within
# PROJECTS_CI_EVENT_STALE_AFTER (default 24h); no ci_status state is backfilled
# from the event log, so state still starts unknown until the first main push.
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
  #          (internal/usage); none for local models. Command Code's
  #          deepseek-cc entries use their own "commandcode" key, distinct
  #          from OpenCode Go's "opencode-go", so the two subscriptions
  #          pace independently: the runner probes Command Code's 5h and
  #          weekly windows (INFRA-117); a failed probe reads as quota
  #          unknown and counts as available, like any provider.
  #   max_concurrent: Helium is held to one at a time: the antigravity
  #          bridge warns that automation beyond one person's normal use
  #          risks the account. Flash Next is Strata's single request lane.
  #          Command Code is held to 2 per entry (4 across both): it is an
  #          unofficial provider bridge on a subscription plan, so start
  #          conservative.
  #   cache_ttl: how long the provider keeps a run's prompt cache warm
  #          (INFRA-37-D, operator's values 2026-12-17): Anthropic's and
  #          Antigravity's last about 5 minutes; DeepSeek's (OpenCode Go and
  #          Command Code alike) about 30; Strata has none, as llama.cpp
  #          reuses the slot for the next request. A run woken after a
  #          wait longer than this, with more than 20K tokens of context,
  #          is compacted with pi-vcc before the wake. Nix-only like quota:
  #          the database can't override it (internal/catalog/overrides.go).
  #   Tier 3 has two fallbacks after Helium (2026-12-17): deepseek-max
  #   (Go's DeepSeek at max thinking) and deepseek-cc-max (Command Code).
  # Go is listed before Command Code at each tier so today's OpenCode Go
  # dispatch stays first and Command Code is the overflow fallback; both
  # are separate catalog ids/backends, not a hidden DeepSeek pool.
  modelCatalog = {
    models = [
      {
        id = "opus";
        label = "Claude Opus 5.5 · medium";
        tier = 4;
        backend = "pi:claude-bridge/claude-opus-5-5:medium";
        quota = "claude";
        cache_ttl = "5m";
        max_concurrent = 2;
        notes = "Claude Pro, through Claude Code's login";
      }
      {
        id = "helium";
        label = "Gemini Helium · high";
        tier = 3;
        backend = "pi:antigravity/gemini-helium-high:high";
        quota = "antigravity";
        cache_ttl = "5m";
        max_concurrent = 1;
        notes = "Google AI Pro, through agy's login";
      }
      {
        id = "deepseek-max";
        label = "DeepSeek V4.1 Flash · max";
        tier = 3;
        backend = "go:deepseek-v4.1-flash:max";
        quota = "opencode-go";
        cache_ttl = "30m";
        max_concurrent = 6;
        notes = "OpenCode Go, max thinking";
      }
      {
        id = "deepseek-cc-max";
        label = "DeepSeek V4.1 Flash · max (Command Code)";
        tier = 3;
        backend = "pi:commandcode/deepseek/deepseek-v4.1-flash:max";
        quota = "commandcode";
        cache_ttl = "30m";
        max_concurrent = 2;
        notes = "Command Code, max thinking";
      }
      {
        id = "deepseek";
        label = "DeepSeek V4.1 Flash · high";
        tier = 2;
        backend = "go:deepseek-v4.1-flash:high";
        quota = "opencode-go";
        cache_ttl = "30m";
        max_concurrent = 6;
        notes = "OpenCode Go";
      }
      {
        id = "deepseek-cc";
        label = "DeepSeek V4.1 Flash · high (Command Code)";
        tier = 2;
        backend = "pi:commandcode/deepseek/deepseek-v4.1-flash:high";
        quota = "commandcode";
        cache_ttl = "30m";
        max_concurrent = 2;
        notes = "Command Code";
      }
      {
        id = "flash-next";
        label = "Qwen3.8 Flash Next · high";
        tier = 1;
        backend = "qwen:high";
        cache_ttl = "0s";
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
      config,
      lib,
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

      labels.app = app;
      uid = 65532;
    in
    {
      options.shamrock.kubernetes.projects.armAutoMerge = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Let the Projects runner enable merge-queue auto-merge on reviewed agent PRs (PROJECTS_ARM_AUTO_MERGE). Normally keep off until INFRA-121's merge queue and protected ruleset are applied; arming without them could merge directly. Turned on 2026-12-18 (INFRA-128) after that ruleset was live.";
      };
      config = {
        # Operator turned arming on 2026-12-18 (INFRA-128), after INFRA-121's
        # merge queue and protected ruleset were applied.
        shamrock.kubernetes.projects.armAutoMerge = true;

        # Confidential OIDC PKCE web client; Kyverno clones its generated Secret
        # (`keycloak/keycloak-client-web-projects-secret`) into `projects`.
        shamrock.keycloak.webClients.${app} = {
          name = "Shamrock Projects";
          redirectUris = [ "https://${publicName}/auth/callback" ];
          public = false;
        };

        shamrock.keycloak.workloads.herdr.audiences = [ app ];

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
                        # Failed GitHub webhook delivery recovery (INFRA-93):
                        # cap scheduled redeliveries before abandoning a delivery
                        # (code default 5).
                        PROJECTS_WEBHOOK_RECOVERY_MAX_ATTEMPTS = "5";
                        # Merge-queue auto-merge arming (INFRA-126): dormant
                        # by default; see the file header for why.
                        PROJECTS_ARM_AUTO_MERGE = if config.shamrock.kubernetes.projects.armAutoMerge then "on" else "off";
                        PROJECTS_MODEL_CATALOG = builtins.toJSON modelCatalog;
                        # Main CI state from webhooks (INFRA-134): only check
                        # runs/suites of this app (keys/default.nix, the one
                        # nixbot reports as) count. Thresholds measured on
                        # main's builds on 2026-12-18 (see the header); these
                        # are the code defaults, listed so they are tuned here.
                        PROJECTS_CI_APP_ID = toString keys.shamrockCiGithubAppId;
                        PROJECTS_CI_FAILURE_CONFIRM = "10m";
                        PROJECTS_CI_NO_CHECKS_AFTER = "15m";
                        PROJECTS_CI_BUILD_STUCK_AFTER = "30m";
                        PROJECTS_CI_EFFECTS_STUCK_AFTER = "1h";
                        PROJECTS_CI_RECONCILE_INTERVAL = "60s";
                        PROJECTS_CI_HISTORY_RETENTION = "168h";
                        PROJECTS_CI_MAX_RUNS_PER_HEAD = "300";
                        PROJECTS_CI_EVENT_STALE_AFTER = "24h";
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
