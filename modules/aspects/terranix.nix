# Terranix: infrastructure-as-Nix, alongside the NixOS config, in one aspect.
#
# `terranix` is registered as a den class, so one aspect carries both halves of
# an application -- what it runs as, and what it needs to exist in the world:
#
#   den.aspects.vaultwarden = { host, ... }: {
#     nixos.services.vaultwarden.enable = true;
#     terranix.resource.cloudflare_dns_record."vault_${host.name}" = { ... };
#   };
#
#   den.aspects.helianthus-oci-e2-1micro-000.includes = [ den.aspects.vaultwarden ];
#
# That single `includes` does both: the nixos half lands on that host, and the
# terranix half lands in the account-wide stack below. Assign the aspect to a
# second host and the parametric resource name fans out into a second record --
# verified, not assumed.
#
# Class names are not hardcoded in den; `den.classes` is an open registry, and
# terranix is the pattern den's own docs and templates use.
#
# The collector is attached at *flake* scope rather than per host, because den
# collects a class bucket from the policy's own scope downwards -- flake scope
# sweeps the whole tree, host subtrees included, into one stack. That is what
# Cloudflare wants: DNS is an account-wide namespace, not a per-machine one.
#
# Den's shipped terranix demo uses terranix.flakeModule, which is flake-parts.
# This repo is a bare evalModules (see flake.nix), so we call the lower-level
# terranix.lib.terranixConfiguration and wrap OpenTofu ourselves.
#
#   nix build .#cloudflare.config   -- read the generated config.tf.json
#   just cf-plan / just cf-apply
{
  den,
  inputs,
  lib,
  ...
}:
let
  system = "x86_64-linux";
  pkgs = inputs.nixpkgs.legacyPackages.${system};

  # Providers come from the store, not the network: nixpkgs lays them out as a
  # filesystem mirror and points tofu at it with NIX_TERRAFORM_PLUGIN_DIR, so
  # `tofu init` needs no registry access.
  tofu = pkgs.opentofu.withPlugins (p: [ p.cloudflare_cloudflare ]);

  # One runnable stack. `apply` is the derivation; the others hang off passthru,
  # which is how terranix exposes its own scripts -- a flake output has to be a
  # derivation, so nesting goes through passthru.
  mkStack =
    {
      name,
      workdir,
      modules,
      # sops file the values below are pulled from at run time.
      secretsFile ? "secrets/cloudflare.yaml",
      # env var -> key within that file. Decrypted into the environment just
      # before tofu runs, so no secret is ever written to the store or to disk.
      # TF_VAR_* entries feed `variable` blocks in the terranix config.
      secretEnv ? { },
    }:
    let
      config = inputs.terranix.lib.terranixConfiguration { inherit system modules; };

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
            # The store copy is the config. Symlinked rather than written so a
            # stale hand-edit in the workdir cannot shadow it.
            ln -sfn ${config} ${workdir}/config.tf.json

            ${lib.concatStringsSep "\n" (
              lib.mapAttrsToList (envVar: key: ''
                ${envVar}="$(sops decrypt --extract '["cloudflare"]["${key}"]' ${secretsFile})"
                export ${envVar}
              '') secretEnv
            )}

            cd ${workdir}
            # -upgrade: the provider is whatever this nixpkgs builds, and the
            # mirror holds only that build. The gitignored lock file pins the
            # checksum of the last one seen, so without this every nixpkgs bump
            # that rebuilds the provider fails init with a checksum mismatch
            # (2026-11-24, 5.19.1). Nix is the pin; the lock file is a cache.
            tofu init -input=false -upgrade >/dev/null
            exec tofu ${subcommand} "$@"
          '';
        };

      scripts = lib.genAttrs [ "plan" "apply" "destroy" "init" "show" ] mkScript;
    in
    scripts.apply.overrideAttrs {
      inherit name;
      passthru = scripts // { inherit config; };
    };
in
{
  # Register the class. Without this, a `terranix = { ... }` key on an aspect is
  # not recognised as class content and is silently ignored.
  den.classes.terranix = { };

  den.policies.cloudflare-stack = _: [
    (den.lib.policy.instantiate {
      name = "cloudflare";
      class = "terranix";
      instantiate =
        { modules, ... }:
        mkStack {
          name = "cloudflare";
          workdir = "tf/cloudflare";
          inherit modules;
          secretEnv = {
            # The provider reads its credential straight from the environment,
            # so no `variable` block is needed for it.
            CLOUDFLARE_API_TOKEN = "api_token";
            # Pocket ID's OIDC client secret for the Access identity provider.
            # Feeds a `variable` block -- see tf/cloudflare/idps.nix.
            TF_VAR_pocket_id_client_secret = "pocket_id_client_secret";
          };
        };
      intoAttr = [
        "packages"
        system
        "cloudflare"
      ];
    })
  ];

  den.schema.flake.includes = [ den.policies.cloudflare-stack ];
}
