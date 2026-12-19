# What CI (nixbot, ../hosts/nixbot/) builds: the flake's `checks`. nixbot
# evaluates `checks.<system>` for its evalSystems with nix-eval-jobs and
# builds every attribute, reporting each as a GitHub check run; a PR is green
# when all of them build. `nix flake check` builds the same set locally.
#
#   host-<name>         every host's system (toplevel): a PR that breaks a
#                       host's evaluation or build turns red before anyone
#                       deploys it. sops-nix validates the secrets files'
#                       structure without decrypting them, so CI needs no
#                       key.
#   k8s-<env>           each nixidy environment (bootstrap and day-2), with
#                       its Nix images, which `just k8s render` would commit.
#   arista-startup-config, easysmart-config, tofu-cloudflare, tofu-openbao:
#                       the generated switch configs and each OpenTofu
#                       stack's JSON.
#   nixfmt              every .nix file formatted (nixfmt, the flake's
#                       nixpkgs' version).
#   alert-rules-<env>   every VMRule each day-2 environment renders passes
#                       `vmalert -dryRun` (nixpkgs' vmalert, the version
#                       the cluster runs: MetricsQL, LogsQL and annotation
#                       templates), every alerting rule has a summary, a
#                       description ending in what to check first ("Check
#                       first:") and a severity of critical, warning, info
#                       or none (../kubernetes/apps/_alert-rules.nix), and
#                       the VMAlertmanager's config passes `amtool
#                       check-config` (../kubernetes/apps/alerting.nix).
#   heartbeat           the dead-man's switch receiver's end-to-end test
#                       (../aspects/services/heartbeat/).
#   herdr-continuity-extension-tests
#                       the pi continuity extension's own node:test suite
#                       (unit + AgentSession e2e), against nixpkgs-unstable's
#                       pi-coding-agent, the package herdr runs.
#   projects-go, projects-knobs
#                       Projects' Go tests against a throwaway PostgreSQL,
#                       with vet, gofmt and -race, and its PROJECTS_*
#                       knob allowlist (../kubernetes/apps/_projects/
#                       checks.nix).
#   ci-python-tests     the unit tests of this directory's Python drivers
#                       (_test_switch_ci.py, _test_tofu_apply.py,
#                       _test_pr_metrics.py), which nothing ran before
#                       2026-12-18.
#   agent-context-budget
#                       the herdr global agent guide (seeded as every CLI's
#                       rules file) is <= 3 KB, and every
#                       ~/.config/herdr/docs/* link in it exists in the
#                       docs directory seeded beside it; the repo root
#                       AGENTS.md is <= 8 KB, and every docs/... path it
#                       names exists under docs/.
#
# aarch64 hosts (the Pis, the a1flex4) are under aarch64-linux, which nixbot
# evaluates itself and builds on the hellebores under qemu (../hosts/nixbot/).
#
# Effects (the k8s render, the deploys, the deploy plan) are the
# `herculesCI` output, in ./effects.nix. Their dependencies are checks here
# too:
#
#   effect-<name>, effect-manual-<name>, effect-event-<name>
#                       each push, manual (Run now) and pull_request effect's
#                       dependency derivation (stdenv's inputDerivation, or
#                       hercules' `dependencies`): building it builds
#                       everything the effect would use, without running it.
#                       What nixbot's own effect checks did, one Nix
#                       evaluation after another after the build (~1.5
#                       min for 16); here they are evaluated with the rest
#                       of the build by iets, in parallel and cached, and
#                       nixbot's are off (NIXBOT_EFFECT_CHECKS=0,
#                       ../hosts/nixbot/). Evaluated as main's push: what
#                       runs after a merge. A failure is red like any check.
{
  config,
  inputs,
  lib,
  ...
}:
let
  hostsOf =
    system:
    lib.filterAttrs (
      _: c: c.pkgs.stdenv.hostPlatform.system == system
    ) config.flake.nixosConfigurations;

  hostChecks =
    system:
    lib.mapAttrs' (name: c: lib.nameValuePair "host-${name}" c.config.system.build.toplevel) (
      hostsOf system
    );

  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  packages = config.flake.packages.x86_64-linux;
  # herdr's flake-managed home files, for agent-context-budget.
  herdrHomeFiles = config.flake.nixosConfigurations.herdr.config.shamrock.herdr.home.files;

  projectsChecks = import ../kubernetes/apps/_projects/checks.nix { inherit pkgs; };

  # The effects as nixbot sees them after a push to main, and the
  # derivation nixbot's effect checks built for each
  # (nixbot_effects/eval.py, instantiate_effect_deps).
  hci = config.flake.herculesCI {
    primaryRepo = {
      branch = "main";
      tag = null;
    };
  };
  effectDeps = e: e.dependencies or (e.run or e).inputDerivation;
  effectChecks =
    prefix: effects:
    lib.mapAttrs' (name: e: lib.nameValuePair "effect-${prefix}${name}" (effectDeps e)) effects;

  # See the header. The rules are read from the rendered environment, so
  # what is checked is what Argo applies.
  alertRules =
    name: env:
    pkgs.runCommand "alert-rules-${name}"
      {
        nativeBuildInputs = [
          pkgs.yq-go
          pkgs.jq
          pkgs.victoriametrics
          pkgs.prometheus-alertmanager
        ];
        rendered = env.environmentPackage;
      }
      ''
        set -eu
        mkdir rules
        find -L "$rendered" -name 'VMRule-*.yaml' | sort | while read -r f; do
          app=$(basename "$(dirname "$f")")
          yq '.spec' "$f" > "rules/$app-$(basename "$f")"
        done
        ls rules | grep -q . || { echo "no VMRules rendered" >&2; exit 1; }

        vmalert -dryRun -rule='rules/*.yaml' -loggerLevel=ERROR

        bad=$(yq -o=json -I=0 '[.groups[].rules[] | select(.alert)
          | select((.annotations.summary // "") == "" or (.annotations.description // "") == ""
                   or ((.annotations.description // "") | contains("Check first:") | not)
                   or ((.labels.severity // "") | test("^(critical|warning|info|none)$") | not))
          | .alert] | .[]' rules/*.yaml)
        if [ -n "$bad" ]; then
          echo "alerting rules without summary, a description saying what to check first, or a known severity:" >&2
          echo "$bad" >&2
          exit 1
        fi

        find -L "$rendered" -name 'VMAlertmanager-*.yaml' | while read -r f; do
          yq '.spec.configRawYaml' "$f" > alertmanager.yaml
          amtool check-config alertmanager.yaml
        done
        touch "$out"
      '';
in
{
  imports = [ inputs.den.flakeOutputs.checks ];

  flake.checks.aarch64-linux = hostChecks "aarch64-linux";

  flake.checks.x86_64-linux =
    hostChecks "x86_64-linux"
    // lib.mapAttrs' (
      name: env: lib.nameValuePair "k8s-${name}" env.environmentPackage
    ) config.flake.nixidyEnvs.x86_64-linux
    // lib.mapAttrs' (name: env: lib.nameValuePair "alert-rules-${name}" (alertRules name env)) (
      lib.filterAttrs (name: _: !lib.hasSuffix "-bootstrap" name) config.flake.nixidyEnvs.x86_64-linux
    )
    // effectChecks "" hci.onPush.default.outputs.effects
    // effectChecks "manual-" hci.onSchedule.manual.outputs.effects
    // effectChecks "event-" hci.onEvent.pull_request
    // {
      inherit (packages) arista-startup-config easysmart-config;
      heartbeat = (import ../aspects/services/heartbeat/_package.nix { inherit pkgs; }).test;
      projects-go = projectsChecks.go;
      projects-knobs = projectsChecks.knobs;

      ci-python-tests =
        pkgs.runCommand "ci-python-tests"
          {
            # git: _test_pr_metrics.py measures a throwaway repository.
            nativeBuildInputs = [
              pkgs.python3
              pkgs.git
            ];
            src = lib.fileset.toSource {
              root = ./.;
              fileset = lib.fileset.fileFilter (f: f.hasExt "py") ./.;
            };
          }
          ''
            cp -r "$src" ci
            chmod -R u+w ci
            cd ci
            python3 -m unittest discover -s . -p '_test_*.py'
            touch "$out"
          '';
      tofu-cloudflare = packages.tofu-cloudflare.config;
      tofu-openbao = packages.tofu-openbao.config;

      nixfmt =
        pkgs.runCommand "nixfmt-check"
          {
            nativeBuildInputs = [ pkgs.nixfmt ];
            src = lib.fileset.toSource {
              root = ../..;
              fileset = lib.fileset.fileFilter (f: f.hasExt "nix") ../..;
            };
          }
          ''
            cd "$src"
            find . -name '*.nix' -print0 | xargs -0 nixfmt --check
            touch "$out"
          '';

      # The hand-made pi continuity extension (aspects/services/herdr/
      # _extensions-continuity): its own node:test suite, unit tests plus
      # AgentSession e2e tests that load pi's runtime and the extension.
      # Run with nixpkgs-unstable's pi-coding-agent (the package herdr
      # installs), passed as PI_MONOREPO so the test never relies on herdr's
      # store path. Node 24 strips types itself, so no transpiler is needed.
      # TZ is herdr's local zone (America/New_York), which the test's
      # wall-clock reset expectations assume; the Nix sandbox defaults to UTC.
      herdr-continuity-extension-tests =
        let
          unstable = inputs.nixpkgs-unstable.legacyPackages.x86_64-linux;
        in
        pkgs.runCommand "herdr-continuity-extension-tests"
          {
            nativeBuildInputs = [ pkgs.nodejs ];
          }
          ''
            cp -r ${../aspects/services/herdr/_extensions-continuity} extension
            chmod -R u+w extension
            cd extension
            export HOME="$PWD/.home"
            export TMPDIR="$PWD/.tmp"
            export TZ=America/New_York
            mkdir -p "$HOME" "$TMPDIR"
            export PI_MONOREPO=${unstable.pi-coding-agent}/lib/node_modules/pi-monorepo
            set -o pipefail
            node --test --test-reporter=spec tests/continuity.test.ts 2>&1 | tee "$out"
          '';

      # Holds herdr's global agent guide to its 3 KB budget (it targets
      # about 2.5 KB) and requires every ~/.config/herdr/docs/* link in it to
      # exist in the docs directory seeded beside it. Also holds the repo's
      # root AGENTS.md to 8 KB (it targets <= 6 KB) and requires every
      # docs/... path it names to exist under docs/.
      agent-context-budget =
        let
          guide = herdrHomeFiles.".pi/agent/AGENTS.md".source;
          docs = herdrHomeFiles.".config/herdr/docs".source;
          rules = map (path: herdrHomeFiles.${path}.source) [
            ".pi/agent/AGENTS.md"
            ".claude/CLAUDE.md"
            ".gemini/config/GEMINI.md"
            ".config/opencode/AGENTS.md"
          ];
          repoAgents = ../../AGENTS.md;
          repoDocs = ../../docs;
        in
        pkgs.runCommand "agent-context-budget" { } ''
          set -eu
          guide=${guide}
          docs=${docs}
          repo_agents=${repoAgents}
          repo_docs=${repoDocs}

          size=$(stat -c %s "$guide")
          if [ "$size" -gt 3072 ]; then
            echo "herdr agent guide is $size bytes; budget is 3072" >&2
            exit 1
          fi

          for f in ${lib.concatStringsSep " " rules}; do
            if [ "$(stat -c %s "$f")" -gt 3072 ]; then
              echo "$f is over the 3072-byte budget" >&2
              exit 1
            fi
          done

          refs=$(grep -oE '~/\.config/herdr/docs/[A-Za-z0-9._-]+' "$guide" | sort -u || true)
          if [ -z "$refs" ]; then
            echo "herdr agent guide has no ~/.config/herdr/docs/ links" >&2
            exit 1
          fi
          for ref in $refs; do
            name="''${ref##*/}"
            if [ ! -f "$docs/$name" ]; then
              echo "guide links $ref, but $name is not in the seeded docs directory" >&2
              exit 1
            fi
          done
          for name in access.md kubernetes.md nanokvm.md models.md; do
            if [ ! -f "$docs/$name" ]; then
              echo "seeded docs directory lacks $name" >&2
              exit 1
            fi
          done

          repo_size=$(stat -c %s "$repo_agents")
          if [ "$repo_size" -gt 8192 ]; then
            echo "repository AGENTS.md is $repo_size bytes; budget is 8192" >&2
            exit 1
          fi

          repo_refs=$(grep -oE 'docs/[A-Za-z0-9._/-]+' "$repo_agents" | sort -u || true)
          if [ -z "$repo_refs" ]; then
            echo "repository AGENTS.md names no docs/ paths" >&2
            exit 1
          fi
          for ref in $repo_refs; do
            if [ ! -e "$repo_docs/''${ref#docs/}" ]; then
              echo "repository AGENTS.md names $ref, but it is not under docs/" >&2
              exit 1
            fi
          done
          touch "$out"
        '';
    };
}
