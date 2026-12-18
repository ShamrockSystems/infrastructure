# nixbot: the CI service (github:Mic92/nixbot), as a KubeVirt VM on the
# hellebore cluster (namespace `ci`). Its `kubevirt` attr is in
# ../../hosts.nix; its cluster side (the HTTPRoute, the Keycloak client) and
# its Cloudflare side (the public name, Access) are
# ../../kubernetes/apps/nixbot.nix.
#
# What it does: on every push to main and every pull request, evaluate the
# flake's `checks` (../../ci/ci.nix) with `iets eval-jobs`, build them, report
# each as a GitHub check run through the "Shamrock CI" GitHub App, and push
# what it built to the cluster's attic cache. On main only, it then runs the
# flake's effects (../../ci/effects.nix, P5 of the plan): the day-2 render
# into the `manifests` branch and the hosts' deploys, its own included.
#
# Pull requests from forks are ignored outright since 2026-12-18
# (./nixbot-ignore-fork-prs.patch, NIXBOT_IGNORE_FORK_PRS below; INFRA-120):
# the repository is public, and nothing a stranger pushes should evaluate
# or build on hosts that hold deploy rights. A fork PR (GitHub's head repo
# id differs from the base's) gets no check run, no eval, no build, and so
# no PR event effects either (the deploy-plan comment, ../../ci/effects.nix,
# needs the PR's green build, so it never reads OpenBao or nixbot's API for
# one). Same-repository PRs, the operator's and shamrock-agents[bot]'s,
# build as before with no approval click: `prApproval` stays off, as its
# gate would only hold forks behind a button (an `action_required` check),
# not ignore them. The patch drops them on webhook submit, on dispatch
# (work queued before) and in the reconcile sweep after restarts.
#
# Discord alerts (#nixbot, ./nixbot-notify.patch) cover main and merge-queue
# branches (`gh-readonly-queue/*`, INFRA-125): merge-queue builds only alert
# on a failed evaluation or build and link the PR parsed from `pr-<N>` in
# the branch, so green queue builds stay silent.
#
# PR builds and base refresh (./nixbot-base-refresh.patch, INFRA-129,
# INFRA-130, INFRA-132; upstream follow-up
# https://github.com/Mic92/nixbot/issues/328): nixbot builds a PR on
# opened/synchronize/reopened and on edited when the base ref is retargeted,
# not when main advances: a push to main builds only main (reusing the
# merged PR's tree hash), and GitHub Re-run / `nbo build restart` re-runs the
# recorded commit/eval rather than merging the new base. The opt-in
# `[base_refresh]` config in the default branch's nixbot.toml (default off;
# comments there and in docs/workflows.md) queues coalesced refreshes
# through the normal pipeline with no new secret: after a green non-PR main
# build (in mode near or all) one scan is debounced 90 s after the latest
# green build and capped at 600 s from the first pending request, skipping
# closed/merged/draft/fork/conflict PRs, reusable merge trees and failed
# head+base+tree fingerprints; one persisted pending intent per PR (latest
# base fetched at start); near-merge first then oldest request; at most one
# active refresh per project, pausing while a non-refresh main build or a
# deploy/render push effect runs; PR updates supersede and a main move
# cancels/follows up once. Near-merge is the PR label ci:ready (configurable)
# or an approving trusted review; mode near (default when enabled) refreshes
# only near-merge PRs, mode all every eligible open PR, mode off on-demand
# only. On-demand `/refresh` PR comments and
# `POST /api/repos/<forge>/<owner>/<name>/pulls/<n>/refresh` from repo
# writers/owner/member/collaborator, the PR author or a nixbot admin
# coalesce into the same queue in any mode, bypass automatic filters and the
# failed cache, and record skip reasons (unauthorized/fork PRs rejected);
# GET .../refreshes and the repo/build UI show pending/active/skipped/failed
# state. Projects adds ci:ready to the ticket's open non-draft PR as
# shamrock-agents on review-approved, removes it on changes-requested, relies
# on the automatic near-merge refresh after main moves, and posts a targeted
# /refresh comment only when that PR is not marked, its last refresh failed,
# or one was explicitly requested. Rollout: after deploy, enable on main's
# nixbot.toml in mode off and verify /refresh on one PR, then mode near,
# optionally mode all.
#
# The five patches below each say why and when to drop them in their header.
# Base refresh: issue https://github.com/Mic92/nixbot/issues/328; re-check
# the patch when the nixbot input is bumped (or drop it once upstream
# implements opt-in base refresh with equivalent coalescing/caps/priority)
# and update this note and the patch header at that bump.
#
#   GitHub --webhook--> Cloudflare (Access bypass, /webhooks/github only)
#     -> hellebore tunnel -> Istio Gateway -> HTTPRoute nixbot.shamrock.systems
#     -> Service nixbot-http (ClusterIP) -> VM :80 nginx -> nixbot (unix socket)
#   people -> Cloudflare Access (operator policy) -> the same path;
#             nixbot's own login is Keycloak OIDC (client `nixbot`).
#   nixbot -> local nix-daemon -> ssh-ng nix-builder@hellebore0-2 (cluster40)
#                                 (x86_64, and aarch64 under qemu)
#          -> attic push (http://10.246.0.12, token from sops)
#
# Why a VM and not pods: nixbot is one NixOS service with a local Postgres,
# its own Nix store and nix-daemon (builds, gcroots, remote builders), and
# bubblewrap sandboxes for effects later. That is a host, and the
# kubevirt-guest platform makes it one that live-migrates.
#
# Store on the root disk (RBD, replicated), not CephFS: a Nix store is
# millions of small files, hard links and fsyncs, and its SQLite database
# wants local locking; on CephFS each of those is an MDS round trip, on EC
# data pools that are slow for small writes. The store is only a working
# set anyway: attic is what is shared (decided with the operator,
# 2026-12-06).
#
# Builders: the hellebores (x86_64), as the trusted user `nix-builder`
# (../../aspects/nix-builder.nix), with their nix-daemon capped so builds
# can't starve pods or OSDs. Trusted means root-equivalent on the node
# through the daemon's settings, so this VM holding the key is as trusted
# as a node; it will hold deploy rights in P5 anyway. aarch64 (the Pis, the
# a1flex4) is built on the same nodes, emulated with qemu-user.
#
# Secrets (secrets/hosts/nixbot.yaml, flat keys, declared once the file
# exists so the host builds before it does):
#   github-app-key         the Shamrock CI app's private key (PEM)
#   github-webhook-secret  the app's webhook secret
#   oidc-client-secret     Keycloak's generated secret for client `nixbot`
#                          (Secret keycloak/keycloak-client-web-nixbot-secret)
#   attic-push-token       push and pull on cache `hellebore` only
#   builder-ssh-key        private half of keys.nixbotBuilder
#   deploy-ssh-key         private half of keys.nixbotDeploy, only while it
#                          is set (retired 2026-12-10: deploys use OpenBao
#                          certificates, ../../ci/deploy-ca.nix)
#   nixbot-api-token       a personal API token of nixbot's own (Settings ->
#                          API tokens, as the operator), for the deploy-plan
#                          effect to read builds' output paths
#                          (../../ci/effects.nix); used once the key is in
#                          the file
#   discord-webhook        #nixbot Discord channel webhook URL; passed only to
#                          nixbot.service via LoadCredential (never into effect
#                          sandboxes) once the key is in the file (./nixbot-notify.patch)
#
# Deployed by CI itself since 2026-12-15 (deploy-nixbot, ../../ci/effects.nix):
# the effect copies the system over the loopback and `schedule`s it
# (../../aspects/deploy-target.nix, selfSwitch), and this host's own
# detached unit switches once no build or effect is pending or running
# (idleCheck below: a switch restarts nixbot.service, and nixbot never
# resumes an interrupted effect), with the safe switch and the health
# checks below. Its outcome: `journalctl -u shamrock-self-switch`, and the
# next deploy-nixbot's log. `just k8s vm-switch nixbot` still works by
# hand, with the same caveat (wait until no effect runs); first installed
# with `just k8s vm-install nixbot`.
{
  den,
  inputs,
  ipam,
  keys,
  secrets,
  ...
}:
let
  cluster = ipam.kubernetes.clusters.hellebore;
  publicName = "nixbot.shamrock.systems";
  nixbotSecrets = secrets + "/hosts/nixbot.yaml";
  haveSecrets = builtins.pathExists nixbotSecrets;
  # Whether the file has a key: sops leaves key names in plaintext, and
  # sops-nix refuses a declared secret the file lacks.
  hasSecret =
    key:
    haveSecrets && inputs.nixpkgs.lib.hasInfix "\n${key}:" ("\n" + builtins.readFile nixbotSecrets);
  nixCache = import ../../kubernetes/apps/_nix-cache-client.nix { inherit keys; };
  nodeNet = ipam.networks.${cluster.networks.node};
  builderAddress = node: (ipam.staticByName nodeNet node).ipAddress;

  # The operator's Keycloak user (realm shamrock, `cappy`): nixbot matches
  # admins on `oidc:<issuer>:<sub>`, never a username. <issuer> is the whole
  # issuer minus https:// (auth.py at 21b4bfd), realm path included; its docs
  # say "issuer host", and the host alone matched nobody (2026-12-07).
  operator = "oidc:id.shamrock.systems/realms/shamrock:${keys.operatorKeycloakSub}";
in
{
  den.aspects.nixbot = {
    includes = [
      den.aspects.kubevirt-guest
      den.aspects.agent-ro
      den.aspects.deploy-target
      # Host metrics and journal (../../aspects/monitoring-agent.nix).
      den.aspects.monitoring-agent
    ];
    nixos =
      {
        config,
        lib,
        pkgs,
        ...
      }:
      let
        deployEnabled = keys.nixbotDeploy != null;
        apiTokenEnabled = hasSecret "nixbot-api-token";
        # Optional #nixbot Discord webhook for the notification hook patch.
        discordWebhookEnabled = hasSecret "discord-webhook";
        kubernetesTokenDir = config.shamrock.kubevirt.kubernetesTokenDir;
        effectsSecrets = "/run/nixbot-effects/secrets.json";
        effectsSecretsUnits = [
          "nixbot-effects-secrets.service"
          "nixbot.service"
        ];
        # CI's overlay to greennet (ipam.deployOverlay, greennet's end and the
        # why in ../../aspects/services/wg-deploy.nix): the deploys' path to
        # greennet and the NUT Pis. Plain networkd units, like herdr's
        # wg-herdr, so a missing secret takes down only this link. Off until
        # both public keys are in ipam, and then the secrets must be in
        # nixbot.yaml too (wg-deploy-{private,preshared}-key), or the host
        # fails to build.
        wgDeploy = ipam.deployOverlay;
        patchedNixbot = pkgs.applyPatches {
          name = "nixbot-source-patched";
          src = inputs.nixbot;
          # Each patch header says why and when to drop it; base-refresh's
          # upstream follow-up is https://github.com/Mic92/nixbot/issues/328
          # (re-check and update when the nixbot input is bumped).
          patches = [
            ./nixbot-eval-jobs.patch
            ./nixbot-effects-iets.patch
            ./nixbot-notify.patch
            ./nixbot-ignore-fork-prs.patch
            ./nixbot-base-refresh.patch
          ];
        };
        iets = inputs.iets.packages.${pkgs.stdenv.hostPlatform.system}.default;
        ietsEvalCache = "/var/lib/nixbot/eval-cache";
        wgDeployModule.config =
          lib.mkIf (wgDeploy.greennetPublicKey != null && wgDeploy.peers.nixbot.publicKey != null)
            {
              sops.secrets = lib.genAttrs [ "wg-deploy-private-key" "wg-deploy-preshared-key" ] (_: {
                sopsFile = nixbotSecrets;
                owner = "systemd-network";
                mode = "0400";
                restartUnits = [ "systemd-networkd.service" ];
              });
              systemd.network.netdevs."40-${wgDeploy.interface}" = {
                netdevConfig = {
                  Name = wgDeploy.interface;
                  Kind = "wireguard";
                };
                wireguardConfig = {
                  PrivateKeyFile = config.sops.secrets.wg-deploy-private-key.path;
                  RouteTable = "main";
                };
                wireguardPeers = [
                  {
                    PublicKey = wgDeploy.greennetPublicKey;
                    PresharedKeyFile = config.sops.secrets.wg-deploy-preshared-key.path;
                    Endpoint = "${ipam.transit.greennet}:${toString wgDeploy.listenPort}";
                    AllowedIPs = [ "${wgDeploy.greennet}/32" ];
                    PersistentKeepalive = 25;
                  }
                ];
              };
              systemd.network.networks."40-${wgDeploy.interface}" = {
                matchConfig.Name = wgDeploy.interface;
                address = [ "${wgDeploy.peers.nixbot.ipAddress}/32" ];
                linkConfig.RequiredForOnline = "no";
              };
            };
      in
      {
        imports = [
          inputs.nixbot.nixosModules.nixbot
          wgDeployModule
        ];

        # CI deploying the host it runs on (see the header). Its effects
        # reach this sshd over the loopback only: nothing else needs the
        # deploy user here.
        shamrock.deployTarget = {
          from = [
            "127.0.0.1"
            "::1"
          ];
          selfSwitch = {
            enable = true;
            idleInputs = [
              config.services.postgresql.package
              pkgs.util-linux
            ];
            # Idle: nothing pending or running in nixbot's database. Rows
            # older than 6 hours don't count: one left behind by a crash
            # must not hold every self-switch off for good.
            idleCheck = ''
              busy="$(runuser -u postgres -- psql -d nixbot -tA -c "
                SELECT (SELECT count(*) FROM effect_runs e LEFT JOIN builds b ON b.id = e.build_id
                        WHERE e.status IN ('pending', 'running')
                          AND coalesce(e.started_at, b.created_at, now()) > now() - interval '6 hours')
                     + (SELECT count(*) FROM builds
                        WHERE status IN ('pending', 'evaluating', 'building')
                          AND created_at > now() - interval '6 hours')")"
              [ "$busy" = 0 ] || { echo "nixbot busy: $busy build(s)/effect(s)"; exit 1; }
            '';
          };
          healthInputs = with pkgs; [
            curl
            gawk
            iproute2
            systemd
            wireguard-tools
          ];
          healthCheck = ''
            failed=0
            check() {
              local name="$1" out
              shift
              if out="$("$@" 2>&1)"; then
                echo "ok    $name"
              else
                echo "FAIL  $name: $(head -c 300 <<<"$out" | tr '\n' ' ')"
                failed=1
              fi
            }
            handshake() {
              local newest
              newest="$(wg show "$1" latest-handshakes | awk '{ print $2 }' | sort -n | tail -1)"
              [ -n "$newest" ] && [ $(($(date +%s) - newest)) -lt 300 ]
            }

            check "units active" systemctl is-active nixbot nginx postgresql nix-daemon sshd systemd-networkd
            check "nixbot answers" curl -fsS --max-time 10 -o /dev/null http://127.0.0.1/health
            ${lib.optionalString (kubernetesTokenDir != null) ''
              check "Kubernetes token" test -s ${kubernetesTokenDir}/token
            ''}
            if ip link show ${wgDeploy.interface} >/dev/null 2>&1; then
              check "${wgDeploy.interface} handshake" handshake ${wgDeploy.interface}
            fi
            exit "$failed"
          '';
        };

        services.nixbot = {
          enable = true;
          domain = publicName;
          # Cloudflare ends TLS; nginx here is plain HTTP behind the Gateway.
          useHTTPS = true;
          admins = [ operator ];
          privateRepoViewers."github:ShamrockSystems/*" = [ operator ];

          github = {
            enable = lib.mkDefault haveSecrets;
            # keys/default.nix: Projects matches the same id (INFRA-134).
            appId = keys.shamrockCiGithubAppId;
            appSecretKeyFile = config.sops.secrets.github-app-key.path;
            webhookSecretFile = config.sops.secrets.github-webhook-secret.path;
            repoAllowlist = [ "ShamrockSystems/infrastructure" ];
            # Projects are enabled in the web UI by an admin, once.
            topic = null;
          };

          oidc = {
            enable = lib.mkDefault haveSecrets;
            name = "Shamrock";
            discoveryUrl = "https://id.shamrock.systems/realms/shamrock/.well-known/openid-configuration";
            clientId = "nixbot";
            clientSecretFile = config.sops.secrets.oidc-client-secret.path;
          };

          # aarch64 builds go to the hellebores, emulated (buildMachines
          # below); both are evaluated here.
          buildSystems = [
            "x86_64-linux"
            "aarch64-linux"
          ];
          evalSystems = [
            "x86_64-linux"
            "aarch64-linux"
          ];
          # Evaluator: `iets eval-jobs` with a persistent IR cache instead of
          # stock nix-eval-jobs (~11.3-12.3s vs ~75.7s on herdr at 3 workers,
          # ~100s avg on nixbot; byte-identical drvPaths, outputs and cacheStatus
          # across all 21 checks inside nixbot's bwrap sandbox, 2026-12-09).
          #
          # Rejected: `nix-tarmac` (`--eval-store tarmac://...`), checked on
          # 2026-12-09. nixbot's `nix build` runs without `--eval-store` so
          # newly-evaluated drvs in tarmac:// fail to build, tarmac:// was
          # slower than the daemon here (81s warm / 22.7m cold vs 61s / 63s),
          # and flake_prefetch is already <0.8s.
          #
          # Effects evaluate with iets too, since 2026-12-10
          # (./nixbot-effects-iets.patch, NIXBOT_EFFECTS_IETS below): it was
          # thought impossible because iets' pure mode refuses the local
          # `git+file://` getFlake effects use, but `iets eval --impure` and
          # iets' `nix-instantiate` (impure, like Nix's; writes the .drv
          # files through the daemon and adds the root) take it. Checked
          # with nixbot_effects' own functions on main: the push, schedule
          # and event listings, which effects run, and all 16 effect and
          # dependency derivations identical to Nix's; listings 51.5 -> 7.8
          # s, an effect 11-18 -> 2-4 s. An iets failure retries with Nix.
          # They share the build's IR cache (IETS_CACHE_DIR).
          #
          # Three workers at 2 GiB: an 8 GiB eval cgroup limit
          # (`max_memory_size * (workers + 1)`), inside nixbot.service's 14G
          # MemoryMax beside up to five effect evals (below). iets' peak
          # follows the per-worker cap, not the work: workers grow to it and
          # are replaced. Measured on herdr with nixbot's own select/apply,
          # main's 21 checks, warm cache, in a cgroup (2026-12-10):
          #   3 x 3 GiB  8.90 GiB peak  12.2 s  (5 workers spawned; cold 9.41, 15.5 s)
          #   3 x 2 GiB  5.69 GiB       13.6 s  (7)
          #   3 x 1.5    5.01 GiB       16.3 s  (12)
          #   2 x 2 GiB  4.60 GiB       17.3 s  (7)
          # 2 GiB: 3.2 GiB less for 1.4 s more. Under nix-eval-jobs, two
          # workers at 4 GiB were the limit before three OOMed with effects
          # running (2026-12-07).
          evalCommand = [
            (lib.getExe iets)
            "eval-jobs"
            "--cache-dir"
            ietsEvalCache
          ];
          evalWritablePaths = [ ietsEvalCache ];
          evalWorkerCount = 3;
          evalMaxMemorySize = 2048;

          # Patched (./nixbot-eval-jobs.patch): at most three effect
          # evaluations at a time (NIXBOT_EFFECTS_EVAL_JOBS, below): effect
          # discovery and each effect run's instantiation, with iets since
          # 2026-12-10 (below). nixbot used to start every effect check of
          # a build at once, and 11 nix-instantiate of ~1.4-2.1 GiB each
          # OOM-killed three of PR #36's (2026-12-07); since then each
          # effect evaluates only its own host (#57), and the checks are the
          # flake's own (effect-*, built in the build's evaluation). iets'
          # nix-instantiate of an effect: up to 1.47 GiB (a hellebore's,
          # warm cache, on herdr, 2026-12-10), 2-4 s. Three: ~4.4 GiB; with
          # the eval cgroup at its full 8 GiB and nixbot's own ~0.3, ~12.7
          # of the 14G. (Five, as #65 set it for Nix's 1.07 GiB, would be
          # ~15.6 with iets.)
          #
          # For upstream (github:Mic92/nixbot, not reported yet): the patch
          # is opt-in and changes nothing unset; as a proper option it
          # would be an `effects.evalJobs` setting rather than an
          # environment variable. Drop the patch when nixbot bounds this
          # itself (re-check at each bump of the nixbot input: the patch
          # failing to apply is the reminder).
          packages.nixbot =
            config.services.nixbot.packages.python.pkgs.callPackage "${patchedNixbot}/packages/nixbot.nix"
              {
                inherit (config.services.nixbot.packages) nix-eval-jobs;
              };

          # Effects (../../ci/effects.nix) run on pushes to main only
          # (../../../nixbot.toml).
          # The token for the hellebore deploys, and the lock every deploy
          # holds (deployLockFile in ../../ci/effects.nix; tmpfiles below).
          effects.extraSandboxPaths = [
            kubernetesTokenDir
            "/run/nixbot-deploy"
          ];
          effects.perRepoSecretFiles = lib.mkIf haveSecrets {
            "github:ShamrockSystems/infrastructure" = effectsSecrets;
          };

          uploaders = lib.optional haveSecrets {
            name = "attic";
            command = [
              (lib.getExe' pkgs.attic-client "attic")
              "push"
              "--stdin"
              "shamrock:${cluster.name}"
            ];
            pathsVia = "stdin";
            environment.XDG_CONFIG_HOME = "/run/nixbot-attic";
          };
        };

        sops = lib.mkIf haveSecrets {
          secrets = {
            # nixbot loads these as credentials at start: restart it when
            # one changes, or it keeps the old value (see effects-secrets).
            github-app-key = {
              sopsFile = nixbotSecrets;
              restartUnits = [ "nixbot.service" ];
            };
            github-webhook-secret = {
              sopsFile = nixbotSecrets;
              restartUnits = [ "nixbot.service" ];
            };
            oidc-client-secret = {
              sopsFile = nixbotSecrets;
              restartUnits = [ "nixbot.service" ];
            };
            attic-push-token = {
              sopsFile = nixbotSecrets;
              restartUnits = effectsSecretsUnits;
            };
            builder-ssh-key.sopsFile = nixbotSecrets;
          }
          // lib.optionalAttrs deployEnabled {
            deploy-ssh-key = {
              sopsFile = nixbotSecrets;
              restartUnits = effectsSecretsUnits;
            };
          }
          // lib.optionalAttrs apiTokenEnabled {
            nixbot-api-token = {
              sopsFile = nixbotSecrets;
              restartUnits = effectsSecretsUnits;
            };
          }
          // lib.optionalAttrs discordWebhookEnabled {
            discord-webhook = {
              sopsFile = nixbotSecrets;
              restartUnits = [ "nixbot.service" ];
            };
          };
          # attic reads its token from its config file only.
          templates."attic-config.toml" = {
            owner = "nixbot";
            path = "/run/nixbot-attic/attic/config.toml";
            content = ''
              default-server = "shamrock"
              [servers.shamrock]
              endpoint = "${nixCache.endpoint cluster}"
              token = "${config.sops.placeholder.attic-push-token}"
            '';
          };
        };

        # Remote builders: the cluster's nodes on their node network, for
        # x86_64 and (emulated) aarch64. builders-use-substitutes: each
        # fetches what cache.nixos.org has itself.
        nix = lib.mkIf haveSecrets {
          distributedBuilds = true;
          settings.builders-use-substitutes = true;
          buildMachines = map (node: {
            hostName = builderAddress node;
            sshUser = "nix-builder";
            protocol = "ssh-ng";
            sshKey = config.sops.secrets.builder-ssh-key.path;
            # aarch64 under qemu (../../aspects/nix-builder.nix).
            systems = [
              "x86_64-linux"
              "aarch64-linux"
            ];
            maxJobs = 2;
            speedFactor = 1;
            supportedFeatures = [
              "nixos-test"
              "benchmark"
              "big-parallel"
              "kvm"
            ];
          }) cluster.nodes;
        };
        programs.ssh.knownHosts = lib.genAttrs cluster.nodes (node: {
          hostNames = [ (builderAddress node) ];
          publicKey = keys.hostKeys.${node};
        });

        # Effects' secrets (../../ci/effects.nix), in Hercules CI's
        # secrets.json shape. `attic`: the uploaders' push token, for the
        # render and deploy effects to push to the cache (no new credential:
        # the uploaders hold it already). `deploy`: the deploy key.
        # `nixbot-api`: nixbot's own API token, for the deploy plan.
        #
        # Written by jq at boot, not a sops template: a template pastes the
        # value in raw, and an SSH private key's newlines inside a JSON string
        # made nixbot reject the whole file ("Invalid control character at:
        # line 1 column 974", 2026-12-07). Root-only: nixbot loads it as a
        # systemd credential, copied in once at start, so nixbot restarts
        # after this (the secrets' restartUnits), or it keeps the old file.
        systemd.services.nixbot-effects-secrets = lib.mkIf haveSecrets {
          description = "Assemble nixbot's effects secrets";
          wantedBy = [ "nixbot.service" ];
          before = [ "nixbot.service" ];
          serviceConfig = {
            Type = "oneshot";
            RemainAfterExit = true;
            UMask = "0077";
            RuntimeDirectory = "nixbot-effects";
            RuntimeDirectoryMode = "0700";
            RuntimeDirectoryPreserve = true;
          };
          path = [ pkgs.jq ];
          script = ''
            jq -n \
              --rawfile token ${config.sops.secrets.attic-push-token.path} \
              ${lib.optionalString deployEnabled "--rawfile key ${config.sops.secrets.deploy-ssh-key.path}"}${lib.optionalString apiTokenEnabled " --rawfile api ${config.sops.secrets.nixbot-api-token.path}"} \
              '{ attic: { data: { token: ($token | rtrimstr("\n")) } } }
               ${lib.optionalString deployEnabled "+ { deploy: { data: { privateKey: $key } } }"}${lib.optionalString apiTokenEnabled " + { \"nixbot-api\": { data: { token: ($api | rtrimstr(\"\\n\")) } } }"}' \
              >${effectsSecrets}.new
            mv ${effectsSecrets}.new ${effectsSecrets}
          '';
        };
        # The persistent `iets` IR cache (must exist before bwrap --bind mounts
        # it into eval sandboxes), and the deploys' shared lock file
        # (../../ci/effects.nix, holdDeployLock): effects see the lock
        # read-only, which is all flock(1) needs.
        systemd.tmpfiles.rules = [
          "d /var/lib/nixbot 0700 nixbot nixbot - -"
          "d ${ietsEvalCache} 0700 nixbot nixbot - -"
          "d /run/nixbot-deploy 0755 root root -"
          "f /run/nixbot-deploy/lock 0644 root root -"
        ];
        systemd.services.nixbot = lib.mkMerge [
          # The patches (services.nixbot above): at most three effect
          # evaluations at once, with iets and the build's cache; and no
          # effect checks from nixbot, as the flake's checks build every
          # effect's dependencies (effect-* in ../../ci/ci.nix), evaluated
          # with the rest of the build; and no builds of fork PRs (header).
          {
            environment = {
              NIXBOT_EFFECTS_EVAL_JOBS = "3";
              NIXBOT_EFFECTS_IETS = lib.getExe iets;
              IETS_CACHE_DIR = ietsEvalCache;
              NIXBOT_EFFECT_CHECKS = "0";
              NIXBOT_IGNORE_FORK_PRS = "1";
              # The `"default"` sentinel means the repo's default branch only
              # and can't be combined with patterns, so main is spelled out
              # beside the merge-queue branches (INFRA-125).
              NIXBOT_NOTIFY_BRANCHES = "main,gh-readonly-queue/*";
            };
          }
          (lib.mkIf (haveSecrets && discordWebhookEnabled) {
            environment.NIXBOT_NOTIFY_WEBHOOK_FILE = "discord-webhook";
            serviceConfig.LoadCredential = [
              "discord-webhook:${config.sops.secrets.discord-webhook.path}"
            ];
          })
          (lib.mkIf haveSecrets {
            requires = [ "nixbot-effects-secrets.service" ];
            after = [ "nixbot-effects-secrets.service" ];
          })
          # The Kubernetes API token for ServiceAccount ci/nixbot
          # (`kubernetesApi` in ../../hosts.nix; RBAC in
          # ../../kubernetes/apps/nixbot.nix), for the hellebore deploys.
          # It is root:107 mode 640 in the guest: the service, not the user,
          # gets that group, and effects see the directory read-only
          # (extraSandboxPaths below). The token lives 10 minutes and
          # rotates; nothing stores it.
          { serviceConfig.MemoryMax = "14G"; }
          {
            serviceConfig.SupplementaryGroups = [ "kubernetes-token" ];
            unitConfig.RequiresMountsFor = [ kubernetesTokenDir ];
          }
        ];

        # Memory. On 2026-12-07 (16 GiB, no caps) the guest ran out: usable
        # memory 21 MB, ~2,100 major faults a second, and no OOM kill for
        # minutes, because without swap the kernel evicts program code and
        # re-reads it instead. sshd stopped answering, so nothing could get
        # in to fix it; the VM had to be restarted.
        #
        # So nixbot and the Nix daemon each get a hard cap (MemoryMax, never
        # MemoryHigh: without swap MemoryHigh stalls instead of failing, as
        # on the builders, ../../aspects/nix-builder.nix). Past it the kernel
        # OOM-kills inside that cgroup only: an evaluation worker or an
        # effect dies, its build goes red, and sshd, Postgres and the rest of
        # the guest keep running. nixbot.service holds nix-eval-jobs, the
        # effects' evaluation, the effects and their private Nix daemons;
        # nix-daemon.service the local builds and copies. Postgres and the
        # system keep the remaining ~4 GiB of 24.
        systemd.services.nix-daemon.serviceConfig.MemoryMax = "6G";

        # The Gateway reaches nginx here through the ClusterIP Service.
        networking.firewall.allowedTCPPorts = [ 80 ];
      };
  };
}
