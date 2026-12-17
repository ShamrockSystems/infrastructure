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
#   herdr-continuity-extension-tests
#                       the pi continuity extension's own node:test suite
#                       (unit + AgentSession e2e), against nixpkgs-unstable's
#                       pi-coding-agent, the package herdr runs.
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
in
{
  imports = [ inputs.den.flakeOutputs.checks ];

  flake.checks.aarch64-linux = hostChecks "aarch64-linux";

  flake.checks.x86_64-linux =
    hostChecks "x86_64-linux"
    // lib.mapAttrs' (
      name: env: lib.nameValuePair "k8s-${name}" env.environmentPackage
    ) config.flake.nixidyEnvs.x86_64-linux
    // effectChecks "" hci.onPush.default.outputs.effects
    // effectChecks "manual-" hci.onSchedule.manual.outputs.effects
    // effectChecks "event-" hci.onEvent.pull_request
    // {
      inherit (packages) arista-startup-config easysmart-config;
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
    };
}
