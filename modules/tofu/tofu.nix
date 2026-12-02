# OpenTofu stacks, as Nix: one per account we manage, each its own den class.
#
# A stack is declared once, under `shamrock.tofu.stacks.<name>` (see
# ./cloudflare/cloudflare.nix). Declaring it registers `<name>` as a den class,
# so any aspect, included anywhere, can carry resources for that account next
# to the NixOS config they belong with:
#
#   den.aspects.vaultwarden = { host, ... }: {
#     nixos.services.vaultwarden.enable = true;
#     cloudflare.resource.cloudflare_dns_record."vault_${host.name}" = { ... };
#   };
#
# and a flake-scope policy collects that class from the whole tree into one
# terranix config, wrapped as `packages.x86_64-linux.tofu-<name>` with plan,
# apply, init and show on its passthru.
#
# Why a class per stack rather than one `terranix` class: each account has its
# own credentials, its own state and its own blast radius, so which stack a
# resource lands in should be said where the resource is written. With one
# class, an OCI instance and a Cloudflare record would share a config, a
# token-laden environment and a state file. The class name is the stack name,
# so `cloudflare.resource...` reads as what it is, and a future
# `oci.resource.oci_core_instance` sits on the host aspect it creates.
#
# The collector is attached at *flake* scope, because den collects a class
# bucket from the policy's own scope downwards: flake scope sweeps every host
# subtree into one stack. That is what an account wants -- DNS is an
# account-wide namespace, not a per-machine one. Assign an aspect with a
# parametric resource name to a second host and it fans out into a second
# resource.
#
# Den's shipped terranix demo uses terranix.flakeModule, which is flake-parts.
# This repo is a bare evalModules (see flake.nix), so we call the lower-level
# terranix.lib.terranixConfiguration and wrap OpenTofu ourselves.
#
#   nix build .#tofu-<name>.config        read the generated config.tf.json
#   just tofu plan <name> / just tofu apply <name>
{
  config,
  den,
  inputs,
  lib,
  ...
}:
let
  system = "x86_64-linux";
  pkgs = inputs.nixpkgs.legacyPackages.${system};
  stacks = config.shamrock.tofu.stacks;

  # One runnable stack. `apply` is the derivation; the others hang off passthru,
  # which is how terranix exposes its own scripts -- a flake output has to be a
  # derivation, so nesting goes through passthru.
  mkStack =
    name: stack: modules:
    let
      config = inputs.terranix.lib.terranixConfiguration { inherit system modules; };

      # Providers come from the store, not the network: nixpkgs lays them out
      # as a filesystem mirror and points tofu at it with
      # NIX_TERRAFORM_PLUGIN_DIR, so `tofu init` needs no registry access.
      tofu = pkgs.opentofu.withPlugins stack.providers;

      # State and the provider cache live outside the source, gitignored:
      # the Nix is the source of truth, and losing state costs a round of
      # `tofu import`, not any resource.
      workdir = ".tofu/${name}";

      mkScript =
        subcommand:
        pkgs.writeShellApplication {
          name = subcommand;
          runtimeInputs = [
            tofu
            pkgs.sops
            pkgs.git
          ];
          text = ''
            # Anchor to the repo, not $PWD: these run from `nix run`/`just`.
            repo="$(git rev-parse --show-toplevel)"
            cd "$repo"

            mkdir -p ${workdir}

            # Until 2026-12-02 a stack's state lived beside its source, in
            # tf/<name>/. Carry it over once, rather than let a plan against
            # an empty state propose recreating every resource in the account.
            if [ -f tf/${name}/terraform.tfstate ] && [ ! -e ${workdir}/terraform.tfstate ]; then
              echo "moving tf/${name}/ state to ${workdir}/" >&2
              mv tf/${name}/terraform.tfstate* ${workdir}/
            fi

            # The store copy is the config. Symlinked rather than written so a
            # stale hand-edit in the workdir cannot shadow it.
            ln -sfn ${config} ${workdir}/config.tf.json

            ${lib.concatStringsSep "\n" (
              lib.mapAttrsToList (envVar: key: ''
                ${envVar}="$(sops decrypt --extract '["${name}"]["${key}"]' ${stack.secretsFile})"
                export ${envVar}
              '') stack.secretEnv
            )}

            cd ${workdir}
            # -upgrade: the provider is whatever this nixpkgs builds, and the
            # mirror holds only that build. The gitignored lock file pins the
            # checksum of the last one seen, so without this every nixpkgs bump
            # that rebuilds the provider fails init with a checksum mismatch
            # (2026-11-24, cloudflare 5.19.1). Nix is the pin; the lock file is
            # a cache.
            tofu init -input=false -upgrade >/dev/null
            exec tofu ${subcommand} "$@"
          '';
        };

      scripts = lib.genAttrs [ "plan" "apply" "destroy" "init" "show" ] mkScript;
    in
    scripts.apply.overrideAttrs {
      name = "tofu-${name}";
      passthru = scripts // {
        inherit config;
      };
    };
in
{
  options.shamrock.tofu.stacks = lib.mkOption {
    description = "OpenTofu stacks, one per account. Each name is also a den class.";
    default = { };
    type = lib.types.attrsOf (
      lib.types.submodule (
        { name, ... }:
        {
          options = {
            providers = lib.mkOption {
              type = lib.types.functionTo (lib.types.listOf lib.types.package);
              description = "Picks this stack's providers from nixpkgs' terraform-providers: `p: [ p.cloudflare_cloudflare ]`.";
            };
            secretsFile = lib.mkOption {
              type = lib.types.str;
              default = "secrets/${name}.yaml";
              description = "sops file, relative to the repo root, that secretEnv reads from, under the top-level key `<name>`.";
            };
            secretEnv = lib.mkOption {
              type = lib.types.attrsOf lib.types.str;
              default = { };
              description = ''
                Environment variable -> key under `<name>` in secretsFile.
                Decrypted into the environment just before tofu runs, so no
                secret is ever written to the store or to disk. TF_VAR_*
                entries feed `variable` blocks in the terranix config.
              '';
            };
          };
        }
      )
    );
  };

  config = {
    # Register each class. Without this, a `<name> = { ... }` key on an aspect
    # is not recognised as class content and is silently ignored.
    den.classes = lib.mapAttrs (_: _: { }) stacks;

    den.policies = lib.mapAttrs' (
      name: stack:
      lib.nameValuePair "tofu-${name}" (_: [
        (den.lib.policy.instantiate {
          inherit name;
          class = name;
          instantiate = { modules, ... }: mkStack name stack modules;
          intoAttr = [
            "packages"
            system
            "tofu-${name}"
          ];
        })
      ])
    ) stacks;

    den.schema.flake.includes = map (name: den.policies."tofu-${name}") (lib.attrNames stacks);
  };
}
