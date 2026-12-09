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
#   arista-startup-config, tofu-cloudflare, tofu-openbao: the generated
#                       switch config and each OpenTofu stack's JSON.
#   nixfmt              every .nix file formatted (nixfmt, the flake's
#                       nixpkgs' version).
#
# aarch64 hosts (the Pis, the a1flex4) are under aarch64-linux, which nixbot
# evaluates itself and builds on the hellebores under qemu (../hosts/nixbot/).
#
# Effects (the k8s render, later deploys) are the `herculesCI` output, in
# ./effects.nix.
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
in
{
  imports = [ inputs.den.flakeOutputs.checks ];

  flake.checks.aarch64-linux = hostChecks "aarch64-linux";

  flake.checks.x86_64-linux =
    hostChecks "x86_64-linux"
    // lib.mapAttrs' (
      name: env: lib.nameValuePair "k8s-${name}" env.environmentPackage
    ) config.flake.nixidyEnvs.x86_64-linux
    // {
      inherit (packages) arista-startup-config;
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
    };
}
