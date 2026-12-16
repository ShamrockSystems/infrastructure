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
#
# State (since 2026-12, phase 1 of ~/plans/iac-deploys.md on herdr): in the
# cluster's object store, s3://tofu-state/<stack>/terraform.tfstate
# (../kubernetes/apps/tofu-state.nix), so CI can plan and apply too. Until
# then it was local, in .tofu/<stack>/; `just tofu migrate <stack>` moves it
# once, and the wrapper refuses to run while a local state is still there.
#   - Locking: OpenTofu's S3 lockfile (use_lockfile), a conditional PUT.
#   - Encryption: OpenTofu's own (aes_gcm, key from a pbkdf2 passphrase),
#     before the state leaves the machine: the Cloudflare state holds the
#     Access IdP's client secret. The config goes in through TF_ENCRYPTION,
#     so the passphrase stays in the environment, like the provider tokens.
#     Plans saved with -out are encrypted with it too.
#   - Credentials: secrets/tofu.yaml (operator-only), key `state`: the
#     bucket owner's keys and the passphrase. Not OpenBao, so the operator's
#     Cloudflare apply never depends on the cluster's secrets service.
#   - Backups: after every apply the wrapper pulls the state into
#     .tofu/<stack>/backups/ (plaintext, gitignored, the last 30), what to
#     restore from if the object store is gone. The bucket is versioned too.
#   - The backend block is a separate file (`passthru.backend`), so the
#     config CI checks (`passthru.config`) is the same as before.
{
  config,
  den,
  inputs,
  ipam,
  lib,
  ...
}:
let
  system = "x86_64-linux";
  pkgs = inputs.nixpkgs.legacyPackages.${system};
  stacks = config.shamrock.tofu.stacks;

  # Where every stack's state lives (../kubernetes/apps/tofu-state.nix).
  hellebore = ipam.kubernetes.clusters.hellebore;
  s3Address = hellebore.loadBalancers.addresses.s3;
  openbaoAddress = hellebore.loadBalancers.addresses.openbao;
  state = {
    bucket = "tofu-state";
    endpoint = "https://${s3Address.name}";
    secretsFile = "secrets/tofu.yaml";
  };
  # OpenTofu's encryption config, for TF_ENCRYPTION. `$passphrase` is filled in
  # by the shell (or `__PASSPHRASE__` by CI's plan script); with migrate,
  # unencrypted state is still read (once, for the move) and written encrypted.
  encryptionConfig =
    {
      migrate ? false,
      passphrase ? ''"$passphrase"'',
    }:
    ''
      key_provider "pbkdf2" "state" {
        passphrase = ${passphrase}
      }
      method "aes_gcm" "state" {
        keys = key_provider.pbkdf2.state
      }
      ${lib.optionalString migrate ''method "unencrypted" "migrate" {}''}
      state {
        method   = method.aes_gcm.state
        enforced = ${if migrate then "false" else "true"}
        ${lib.optionalString migrate "fallback { method = method.unencrypted.migrate }"}
      }
      plan {
        method   = method.aes_gcm.state
        enforced = true
      }
    '';
  encryptionTemplate = pkgs.writeText "tofu-encryption.hcl.tpl" (encryptionConfig {
    passphrase = "__PASSPHRASE__";
  });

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

      # The provider cache, the config symlink and the state backups live
      # outside the source, gitignored: the Nix is the source of truth.
      workdir = ".tofu/${name}";

      # The S3 backend, beside config.tf.json. No credentials: those come from
      # the environment (AWS_*). RGW is not AWS: path-style, any region, and
      # nothing that asks STS or IMDS.
      backend = pkgs.writeText "backend.tf.json" (
        builtins.toJSON {
          terraform.backend.s3 = {
            inherit (state) bucket;
            key = "${name}/terraform.tfstate";
            region = "us-east-1";
            endpoints.s3 = state.endpoint;
            use_path_style = true;
            use_lockfile = true;
            skip_credentials_validation = true;
            skip_region_validation = true;
            skip_requesting_account_id = true;
            skip_metadata_api_check = true;
            skip_s3_checksum = true;
          };
        }
      );

      # The shell that every script starts with: credentials into the
      # environment, the workdir set up, init done. $1 of mkScript's text
      # decides how init treats the backend.
      prelude =
        {
          migrate ? false,
        }:
        ''
          # State backups and plan files are plaintext or secret: owner only.
          umask 077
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
          ${lib.optionalString (!migrate) ''
            if [ -s ${workdir}/terraform.tfstate ]; then
              echo "${name}: state is still local (${workdir}/terraform.tfstate); move it first: just tofu migrate ${name}" >&2
              exit 1
            fi
          ''}

          # The store copies are the config. Symlinked rather than written so
          # a stale hand-edit in the workdir cannot shadow them.
          ln -sfn ${config} ${workdir}/config.tf.json
          ln -sfn ${backend} ${workdir}/backend.tf.json

          ${lib.concatStringsSep "\n" (
            lib.mapAttrsToList (envVar: key: ''
              ${envVar}="$(sops decrypt --extract '["${name}"]["${key}"]' ${stack.secretsFile})"
              export ${envVar}
            '') stack.secretEnv
          )}

          # Never through Cloudflare: its edge rewrites headers the S3
          # backend signs (Accept-Encoding, the SDK's amz-sdk-* headers), so
          # RGW answers SignatureDoesNotMatch (the first migration over WARP,
          # 2026-12-15; hashicorp/terraform#36412). The name must resolve to
          # the load balancer: greennet's RPZ, at home, in the cluster, or
          # over WARP, whose local domain fallback sends this name to
          # greennet (../aspects/services/greennet-tunnel.nix).
          s3addr="$(getent ahostsv4 ${s3Address.name} | awk 'NR == 1 { print $1 }')"
          if [ "$s3addr" != ${s3Address.ipv4} ]; then
            echo "${s3Address.name} resolves to ''${s3addr:-nothing} here, not the load balancer ${s3Address.ipv4}:" >&2
            echo "the state backend must not go through Cloudflare. Use greennet's DNS (at home) or WARP." >&2
            exit 1
          fi

          # The state bucket and the state's encryption (see the header).
          state="$(sops decrypt --output-type json --extract '["state"]' ${state.secretsFile})" || {
            echo "no state credentials in ${state.secretsFile}: just tofu state-setup" >&2
            exit 1
          }
          AWS_ACCESS_KEY_ID="$(jq -r '."access-key-id"' <<<"$state")"
          AWS_SECRET_ACCESS_KEY="$(jq -r '."secret-access-key"' <<<"$state")"
          passphrase="$(jq -r .passphrase <<<"$state")"
          unset state
          export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
          TF_ENCRYPTION="$(cat <<EOF
          ${encryptionConfig { inherit migrate; }}
          EOF
          )"
          unset passphrase
          export TF_ENCRYPTION

          cd ${workdir}
          # -upgrade: the provider is whatever this nixpkgs builds, and the
          # mirror holds only that build. The gitignored lock file pins the
          # checksum of the last one seen, so without this every nixpkgs bump
          # that rebuilds the provider fails init with a checksum mismatch
          # (2026-11-24, cloudflare 5.19.1). Nix is the pin; the lock file is
          # a cache.
        '';

      runtimeInputs = [
        tofu
        pkgs.sops
        pkgs.git
        pkgs.jq
        pkgs.coreutils
        pkgs.findutils
        pkgs.getent
        pkgs.gawk
      ];

      mkScript =
        subcommand:
        pkgs.writeShellApplication {
          name = subcommand;
          inherit runtimeInputs;
          text = prelude { } + ''
            tofu init -input=false -upgrade >/dev/null
            ${
              if subcommand == "apply" then
                ''
                  rc=0
                  tofu apply "$@" || rc=$?
                  # A plaintext copy to restore from (see the header).
                  mkdir -p backups
                  if tofu state pull >"backups/$(date -u +%Y%m%dT%H%M%SZ).tfstate.new"; then
                    for f in backups/*.tfstate.new; do mv "$f" "''${f%.new}"; done
                  else
                    rm -f backups/*.tfstate.new
                    echo "warning: could not back up the state" >&2
                  fi
                  find backups -name '*.tfstate' | sort | head -n -30 | xargs -r rm -f
                  exit "$rc"
                ''
              else
                ''
                  exec tofu ${subcommand} "$@"
                ''
            }
          '';
        };

      # Once per stack: the local state into the bucket, encrypted. Leaves the
      # local copy in pre-s3/ and shows a plan, which should say no changes.
      migrate = pkgs.writeShellApplication {
        name = "migrate";
        inherit runtimeInputs;
        text = prelude { migrate = true; } + ''
          [ -s terraform.tfstate ] || { echo "${name}: no local state to migrate" >&2; exit 1; }
          tofu init -input=false -upgrade -migrate-state -force-copy
          mkdir -p pre-s3
          mv terraform.tfstate* pre-s3/
          echo "${name}: state is in s3://${state.bucket}/${name}/terraform.tfstate; local copy in ${workdir}/pre-s3/" >&2
          echo "checking: the plan below should report no changes" >&2
          tofu plan -input=false -detailed-exitcode -lock=false || {
            rc=$?
            [ "$rc" = 2 ] && echo "${name}: the plan shows changes; compare with pre-s3/ before applying" >&2
            exit "$rc"
          }
        '';
      };
      scripts = lib.genAttrs [ "plan" "apply" "destroy" "init" "show" ] mkScript;
    in
    scripts.apply.overrideAttrs {
      name = "tofu-${name}";
      passthru = scripts // {
        inherit
          config
          backend
          migrate
          tofu
          encryptionTemplate
          ;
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
    # Once, by the operator, after the tofu-state bucket exists: its owner's
    # keys (from the claim's Secret, with the operator's cluster-admin
    # kubeconfig) and a new state passphrase into secrets/tofu.yaml, then
    # versioning and a lifecycle on the bucket. Re-runnable: it updates the
    # keys and never replaces an existing passphrase, which would make every
    # stack's state unreadable.
    flake.packages.${system} = {
      tofu-state-setup = pkgs.writeShellApplication {
        name = "tofu-state-setup";
        runtimeInputs = with pkgs; [
          sops
          jq
          git
          kubectl
          awscli2
          coreutils
        ];
        text = ''
          umask 077
          cd "$(git rev-parse --show-toplevel)"
          file=${state.secretsFile}
          secret="$(kubectl -n tofu-state get secret tofu-state -o json)" || {
            echo "can't read Secret tofu-state/tofu-state (cluster-admin kubeconfig? has Argo synced tofu-state?)" >&2
            exit 1
          }
          set_value() { # <key>, value on stdin
            jq -R . | sops set --value-stdin "$file" "[\"state\"][\"$1\"]"
          }
          if [ ! -e "$file" ]; then
            printf 'state: {}\n' | sops encrypt --filename-override "$file" \
              --input-type yaml --output-type yaml /dev/stdin >"$file.new"
            mv "$file.new" "$file"
            echo "created $file"
          fi
          jq -r '.data.AWS_ACCESS_KEY_ID | @base64d' <<<"$secret" | tr -d '\n' | set_value access-key-id
          jq -r '.data.AWS_SECRET_ACCESS_KEY | @base64d' <<<"$secret" | tr -d '\n' | set_value secret-access-key
          if sops decrypt --extract '["state"]["passphrase"]' "$file" >/dev/null 2>&1; then
            echo "passphrase: kept the existing one"
          else
            head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' | set_value passphrase
            echo "passphrase: generated"
          fi

          AWS_ACCESS_KEY_ID="$(jq -r '.data.AWS_ACCESS_KEY_ID | @base64d' <<<"$secret")"
          AWS_SECRET_ACCESS_KEY="$(jq -r '.data.AWS_SECRET_ACCESS_KEY | @base64d' <<<"$secret")"
          unset secret
          export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION=us-east-1
          s3=(aws --endpoint-url ${state.endpoint} s3api)
          "''${s3[@]}" put-bucket-versioning --bucket ${state.bucket} \
            --versioning-configuration Status=Enabled
          "''${s3[@]}" put-bucket-lifecycle-configuration --bucket ${state.bucket} \
            --lifecycle-configuration '{"Rules":[{"ID":"old-versions","Status":"Enabled","Filter":{"Prefix":""},
              "NoncurrentVersionExpiration":{"NoncurrentDays":180},
              "AbortIncompleteMultipartUpload":{"DaysAfterInitiation":7}}]}'
          echo "bucket: versioning $("''${s3[@]}" get-bucket-versioning --bucket ${state.bucket} --query Status --output text)"
          echo "next: just tofu migrate <stack>, for each stack; then commit $file"
        '';
      };

      # Populate OpenBao kv and the RGW bucket policy for CI's PR plans and
      # Cloudflare applies (phases 2 and 4 of ~/plans/iac-deploys.md): grants
      # `tofu-state-ro` read-only access to the bucket, `tofu-state-rw`
      # read/write/delete on `cloudflare/*`, and copies both S3 keys plus the
      # state passphrase into kv/tofu/{state-ro,state-rw,state-passphrase}. Re-runnable.
      tofu-ci-setup = pkgs.writeShellApplication {
        name = "tofu-ci-setup";
        runtimeInputs = with pkgs; [
          sops
          jq
          git
          kubectl
          awscli2
          openbao
          getent
          gawk
          coreutils
        ];
        text = ''
          umask 077
          cd "$(git rev-parse --show-toplevel)"

          s3addr="$(getent ahostsv4 ${s3Address.name} | awk 'NR == 1 { print $1 }')"
          if [ "$s3addr" != ${s3Address.ipv4} ]; then
            echo "${s3Address.name} resolves to ''${s3addr:-nothing} here, not ${s3Address.ipv4} (use greennet DNS or WARP)" >&2
            exit 1
          fi

          export BAO_ADDR="https://${openbaoAddress.name}"
          bao token lookup >/dev/null 2>&1 || {
            echo "not logged into OpenBao ($BAO_ADDR): run 'BAO_ADDR=$BAO_ADDR bao login -method=oidc' first" >&2
            exit 1
          }
          bao secrets list -format=json | jq -e 'has("kv/")' >/dev/null || {
            echo "kv/ is not mounted in OpenBao yet: run 'just tofu apply openbao' first" >&2
            exit 1
          }

          state="$(sops decrypt --output-type json --extract '["state"]' ${state.secretsFile})" || {
            echo "no state credentials in ${state.secretsFile}: just tofu state-setup" >&2
            exit 1
          }
          owner_key="$(jq -r '."access-key-id"' <<<"$state")"
          owner_secret="$(jq -r '."secret-access-key"' <<<"$state")"
          passphrase="$(jq -r .passphrase <<<"$state")"
          unset state

          ro_secret_name="$(kubectl -n tofu-state get cephobjectstoreuser tofu-state-ro -o jsonpath='{.status.info.secretName}' 2>/dev/null || true)"
          [ -n "$ro_secret_name" ] || ro_secret_name="rook-ceph-object-user-shamrock-tofu-state-ro"
          ro_secret="$(kubectl -n tofu-state get secret "$ro_secret_name" -o json)" || {
            echo "can't read Secret tofu-state/$ro_secret_name (cluster-admin kubeconfig? has Argo synced tofu-state?)" >&2
            exit 1
          }
          ro_key="$(jq -r '.data.AccessKey | @base64d' <<<"$ro_secret" | tr -d '\n')"
          ro_secret_key="$(jq -r '.data.SecretKey | @base64d' <<<"$ro_secret" | tr -d '\n')"
          unset ro_secret

          rw_secret_name="$(kubectl -n tofu-state get cephobjectstoreuser tofu-state-rw -o jsonpath='{.status.info.secretName}' 2>/dev/null || true)"
          [ -n "$rw_secret_name" ] || rw_secret_name="rook-ceph-object-user-shamrock-tofu-state-rw"
          rw_secret="$(kubectl -n tofu-state get secret "$rw_secret_name" -o json)" || {
            echo "can't read Secret tofu-state/$rw_secret_name (cluster-admin kubeconfig? has Argo synced tofu-state?)" >&2
            exit 1
          }
          rw_key="$(jq -r '.data.AccessKey | @base64d' <<<"$rw_secret" | tr -d '\n')"
          rw_secret_key="$(jq -r '.data.SecretKey | @base64d' <<<"$rw_secret" | tr -d '\n')"
          unset rw_secret

          policy="$(jq -cn '{
            Version: "2012-10-17",
            Statement: [
              {
                Sid: "TofuStateReadOnly",
                Effect: "Allow",
                Principal: { AWS: ["arn:aws:iam:::user/tofu-state-ro"] },
                Action: ["s3:GetObject", "s3:ListBucket", "s3:GetBucketLocation"],
                Resource: ["arn:aws:s3:::${state.bucket}", "arn:aws:s3:::${state.bucket}/*"]
              },
              {
                Sid: "TofuStateCloudflareList",
                Effect: "Allow",
                Principal: { AWS: ["arn:aws:iam:::user/tofu-state-rw"] },
                Action: ["s3:ListBucket", "s3:GetBucketLocation"],
                Resource: ["arn:aws:s3:::${state.bucket}"]
              },
              {
                Sid: "TofuStateCloudflareRW",
                Effect: "Allow",
                Principal: { AWS: ["arn:aws:iam:::user/tofu-state-rw"] },
                Action: ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"],
                Resource: ["arn:aws:s3:::${state.bucket}/cloudflare/*"]
              }
            ]
          }')"
          AWS_ACCESS_KEY_ID="$owner_key" AWS_SECRET_ACCESS_KEY="$owner_secret" AWS_DEFAULT_REGION=us-east-1 \
            aws --endpoint-url ${state.endpoint} s3api put-bucket-policy --bucket ${state.bucket} --policy "$policy"
          unset owner_key owner_secret

          AWS_ACCESS_KEY_ID="$ro_key" AWS_SECRET_ACCESS_KEY="$ro_secret_key" AWS_DEFAULT_REGION=us-east-1 \
            aws --endpoint-url ${state.endpoint} s3api list-objects-v2 --bucket ${state.bucket} --max-keys 1 >/dev/null
          AWS_ACCESS_KEY_ID="$rw_key" AWS_SECRET_ACCESS_KEY="$rw_secret_key" AWS_DEFAULT_REGION=us-east-1 \
            aws --endpoint-url ${state.endpoint} s3api list-objects-v2 --bucket ${state.bucket} --prefix cloudflare/ --max-keys 1 >/dev/null
          echo "bucket policy: tofu-state-ro (read) and tofu-state-rw (cloudflare/* rw) verified"

          export ro_key ro_secret_key rw_key rw_secret_key passphrase
          jq -n '{data: {"access-key-id": env.ro_key, "secret-access-key": env.ro_secret_key}}' \
            | bao write kv/data/tofu/state-ro - >/dev/null
          jq -n '{data: {"access-key-id": env.rw_key, "secret-access-key": env.rw_secret_key}}' \
            | bao write kv/data/tofu/state-rw - >/dev/null
          jq -n '{data: {passphrase: env.passphrase}}' \
            | bao write kv/data/tofu/state-passphrase - >/dev/null
          unset ro_key ro_secret_key rw_key rw_secret_key passphrase
          echo "openbao: wrote kv/tofu/state-ro, kv/tofu/state-rw, and kv/tofu/state-passphrase"

          for tok_name in cloudflare-ro cloudflare-auto cloudflare-full; do
            if bao kv get -format=json "kv/tofu/$tok_name" >/dev/null 2>&1; then
              echo "openbao: kv/tofu/$tok_name already set"
            else
              echo "next: store $tok_name in OpenBao:"
              echo "  IFS= read -rs tok && jq -n --arg t \"\$tok\" '{data: {\"api-token\": \$t}}' | BAO_ADDR=$BAO_ADDR bao write kv/data/tofu/$tok_name - && unset tok"
            fi
          done
        '';
      };
    };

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
