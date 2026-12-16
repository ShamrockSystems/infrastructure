# deploy-plan: what merging a pull request would deploy, as the markdown of
# the PR comment the `deploy-plan` event effect posts (./effects.nix, P5
# step 4 and phase 2 of ~/plans/iac-deploys.md on herdr). This is what the
# operator reads before approving.
#
#   deploy-plan <base.json> <head.json> <modes.json>
#
# base.json and head.json map CI's check names (./ci.nix: host-<name>,
# k8s-<env>, arista-startup-config, easysmart-config, tofu-cloudflare,
# tofu-openbao) to their store paths, for main and for the PR head; the
# effect takes both from nixbot's API, so nothing is evaluated here.
# modes.json maps a host to how it gets the change: "ci" (deployed on
# merge), "chain" (the hellebores, one at a time with the safe switch),
# "safe" (on merge with the safe switch: the Pis, herdr), "self" (nixbot:
# on merge, switched by itself once CI is idle), anything else is said as
# is ("manual").
# $DEPLOY_PLAN_BASE / $DEPLOY_PLAN_HEAD describe the two sides in the header.
# $DEPLOY_PLAN_TOFU_DIR, when set by effects.nix, holds per-stack OpenTofu
# plan summaries and collapsed `tofu show` output produced by `tofu-pr-plan`
# (./_tofu-pr-plan.py) using read-only credentials from OpenBao.
#
# Per host that changes: how it is deployed, reboot needed (kernel, initrd
# or modules differ), the systemd units whose files change (each is
# restarted or reloaded by the switch, unless it opts out), with the ones
# that matter called out, and `nvd diff` of the closures. Per cluster
# environment: the apps whose manifests change. Switch configs: generated
# before/after diffs (`diff -u`). OpenTofu stacks: read-only `tofu plan`
# against the PR's sanitized config.tf.json (substituting main's `provider`
# and `terraform` blocks).
#
# Comparing against main's newest green build, not the PR's merge base: a
# PR behind main also shows main's newer changes, reversed. The header says
# which commit it compared against.
#
# Also declares the OpenBao JWT roles and read-only policies (`openbao` stack)
# that `deploy-plan` uses:
#   - `deploy-plan-secrets`: reads kv/data/tofu/{cloudflare-ro,state-ro,state-passphrase}
#   - `deploy-plan-openbao`: read-only OpenBao introspection for planning the
#     openbao stack (no access to kv, github tokens/config, or signing endpoints)
# Splitting them ensures an untrusted openbao-stack PR cannot import/read
# any KV secret, even though the sanitizer already rejects data sources and
# non-vault resources. Both roles bind `sub` to `:pull_request` and `effect`
# to `deploy-plan`.
{ den, inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
in
{
  den.aspects.deploy-plan-config.openbao = {
    resource.vault_policy.deploy_plan_secrets = {
      name = "deploy-plan-secrets";
      policy = ''
        path "kv/data/tofu/cloudflare-ro" {
          capabilities = ["read"]
        }
        path "kv/data/tofu/state-ro" {
          capabilities = ["read"]
        }
        path "kv/data/tofu/state-passphrase" {
          capabilities = ["read"]
        }
        path "auth/token/revoke-self" {
          capabilities = ["update"]
        }
      '';
    };

    resource.vault_jwt_auth_backend_role.deploy_plan_secrets = {
      backend = "\${vault_jwt_auth_backend.nixbot.path}";
      role_name = "deploy-plan-secrets";
      role_type = "jwt";
      user_claim = "effect";
      bound_audiences = [ "openbao" ];
      bound_claims = {
        sub = "repo:github:ShamrockSystems/infrastructure:pull_request";
        effect = "deploy-plan";
      };
      token_policies = [ "\${vault_policy.deploy_plan_secrets.name}" ];
      token_no_default_policy = true;
      token_ttl = 120;
      token_max_ttl = 120;
    };

    resource.vault_policy.deploy_plan_openbao = {
      name = "deploy-plan-openbao";
      policy = ''
        path "auth/token/lookup-self" {
          capabilities = ["read"]
        }
        path "auth/token/revoke-self" {
          capabilities = ["update"]
        }
        path "sys/mounts" {
          capabilities = ["read"]
        }
        path "sys/mounts/*" {
          capabilities = ["read"]
        }
        path "sys/auth" {
          capabilities = ["read"]
        }
        path "sys/auth/*" {
          capabilities = ["read"]
        }
        # OpenBao 2.6 marks sys/plugins/catalog reads as sudo-protected;
        # without create/update/delete, sudo still permits only read/list.
        path "sys/plugins/catalog/*" {
          capabilities = ["read", "list", "sudo"]
        }
        path "sys/policies/acl" {
          capabilities = ["read", "list"]
        }
        path "sys/policies/acl/*" {
          capabilities = ["read", "list"]
        }
        path "auth/token/roles" {
          capabilities = ["list"]
        }
        path "auth/token/roles/*" {
          capabilities = ["read", "list"]
        }
        path "auth/kubernetes/config" {
          capabilities = ["read"]
        }
        path "auth/kubernetes/role" {
          capabilities = ["list"]
        }
        path "auth/kubernetes/role/*" {
          capabilities = ["read", "list"]
        }
        path "auth/nixbot/config" {
          capabilities = ["read"]
        }
        path "auth/nixbot/role" {
          capabilities = ["list"]
        }
        path "auth/nixbot/role/*" {
          capabilities = ["read", "list"]
        }
        path "auth/keycloak/config" {
          capabilities = ["read"]
        }
        path "auth/keycloak/role" {
          capabilities = ["list"]
        }
        path "auth/keycloak/role/*" {
          capabilities = ["read", "list"]
        }
        path "kubernetes/config" {
          capabilities = ["read"]
        }
        path "kubernetes/roles" {
          capabilities = ["list"]
        }
        path "kubernetes/roles/*" {
          capabilities = ["read", "list"]
        }
        path "ssh-agent/config/ca" {
          capabilities = ["read"]
        }
        path "ssh-agent/roles" {
          capabilities = ["list"]
        }
        path "ssh-agent/roles/*" {
          capabilities = ["read", "list"]
        }
        path "ssh-deploy/config/ca" {
          capabilities = ["read"]
        }
        path "ssh-deploy/roles" {
          capabilities = ["list"]
        }
        path "ssh-deploy/roles/*" {
          capabilities = ["read", "list"]
        }
        path "github/permissionset" {
          capabilities = ["list"]
        }
        path "github/permissionset/*" {
          capabilities = ["read", "list"]
        }
      '';
    };

    resource.vault_jwt_auth_backend_role.deploy_plan_openbao = {
      backend = "\${vault_jwt_auth_backend.nixbot.path}";
      role_name = "deploy-plan-openbao";
      role_type = "jwt";
      user_claim = "effect";
      bound_audiences = [ "openbao" ];
      bound_claims = {
        sub = "repo:github:ShamrockSystems/infrastructure:pull_request";
        effect = "deploy-plan";
      };
      token_policies = [ "\${vault_policy.deploy_plan_openbao.name}" ];
      token_no_default_policy = true;
      token_ttl = 300;
      token_max_ttl = 300;
    };
  };

  den.schema.flake.includes = [ den.aspects.deploy-plan-config ];

  flake.packages.x86_64-linux.tofu-pr-plan =
    let
      scripts = inputs.nixpkgs.lib.fileset.toSource {
        root = ./.;
        fileset = inputs.nixpkgs.lib.fileset.unions [
          ./_ci_common.py
          ./_tofu_common.py
          ./_tofu-pr-plan.py
        ];
      };
    in
    pkgs.writeShellApplication {
      name = "tofu-pr-plan";
      runtimeInputs = with pkgs; [
        cacert
        python3Minimal
      ];
      text = ''
        export SSL_CERT_FILE="${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
        export NIX_SSL_CERT_FILE="$SSL_CERT_FILE"
        exec python3 ${scripts}/_tofu-pr-plan.py "$@"
      '';
    };

  flake.packages.x86_64-linux.deploy-plan = pkgs.writeShellApplication {
    name = "deploy-plan";
    runtimeInputs = with pkgs; [
      coreutils
      diffutils
      findutils
      gawk
      gnugrep
      gnused
      jq
      nix
      nvd
    ];
    # Markdown backticks in single-quoted sed and printf.
    excludeShellChecks = [
      "SC2016"
      "SC2001"
    ];
    text = ''
      export LC_ALL=C
      base="$1" head="$2" modes="$3"
      # GitHub's limit for a comment is 65536 characters.
      budget=60000

      # Units whose restart is worth a second look, as an extended regex
      # on the unit's file name.
      notable='^(strata|llama|litellm|herdr|kubelet|containerd|etcd|kube-|ceph|sshd|nftables|firewall|kea|bind|named|cloudflared|wireguard|systemd-networkd|network|frr|bird|nix-daemon|attic|postgresql|nixbot)'

      path() { jq -r --arg k "$2" '.[$k] // empty' "$1"; }
      realise() { nix-store --realise "$1" >/dev/null 2>&1; }

      # Unit -> the store paths of its file and drop-ins (<unit>.d/*, where
      # NixOS puts its settings for units that come with a package, such
      # as nix-daemon's), for every unit of a system. .wants and the like
      # only link units already listed.
      units() {
        local s="$1/etc/systemd/system" f u
        for f in "$s"/* "$s"/*.d/*; do
          [ -d "$f" ] && continue
          [ -e "$f" ] || continue
          u="''${f#"$s"/}"
          u="''${u%%.d/*}"
          printf '%s %s\n' "$u" "$(readlink -f "$f")"
        done | sort | awk '{ a[$1] = a[$1] "," $2 } END { for (u in a) print u, a[u] }' | sort
      }

      keys="$(jq -rn --slurpfile a "$base" --slurpfile b "$head" '$a[0] + $b[0] | keys[]')"
      changedHosts=()
      for k in $keys; do
        [[ "$k" == host-* ]] || continue
        [ "$(path "$base" "$k")" = "$(path "$head" "$k")" ] || changedHosts+=("''${k#host-}")
      done

      body="$TMPDIR/body.md"
      {
        echo "### Deploy plan"
        echo
        echo "Against main at ''${DEPLOY_PLAN_BASE:-?}; this PR at ''${DEPLOY_PLAN_HEAD:-?}."
        echo
        if [ ''${#changedHosts[@]} = 0 ]; then
          echo "**No host's system changes.**"
        else
          echo "| Host | Deployed | Reboot | Notable units |"
          echo "|---|---|---|---|"
        fi
      } >"$body"

      details="$TMPDIR/details"
      mkdir -p "$details"
      for host in "''${changedHosts[@]}"; do
        old="$(path "$base" "host-$host")" new="$(path "$head" "host-$host")"
        mode="$(jq -r --arg h "$host" '.[$h] // "manual"' "$modes")"
        case "$mode" in
          ci) how="on merge" ;;
          chain | safe) how="on merge, safe switch" ;;
          self) how="on merge, safe switch once CI is idle" ;;
          *) how="**$mode**" ;;
        esac
        if [ -z "$old" ]; then
          echo "| \`$host\` | $how | new host | |" >>"$body"
          continue
        fi
        if [ -z "$new" ]; then
          echo "| \`$host\` | | removed | |" >>"$body"
          continue
        fi
        if ! realise "$old" || ! realise "$new"; then
          echo "| \`$host\` | $how | ? | closure not in the store |" >>"$body"
          continue
        fi

        reboot=no
        for f in kernel initrd kernel-modules; do
          if [ "$(readlink -f "$old/$f")" != "$(readlink -f "$new/$f")" ]; then
            reboot="**yes** ($f)"
            break
          fi
        done

        changed="$(join -a1 -a2 -e - -o 0,1.2,2.2 <(units "$old") <(units "$new") \
          | awk '$2 != $3 { print $1 }')"
        hits="$(grep -E "$notable" <<<"$changed" | sed 's/.*/`&`/' | paste -sd ' ' - || true)"
        echo "| \`$host\` | $how | $reboot | ''${hits:-} |" >>"$body"

        {
          echo "<details><summary><code>$host</code>: $(grep -c . <<<"$changed" || true) unit file(s) change</summary>"
          echo
          if [ -n "$changed" ]; then
            echo "Units (restarted or reloaded by the switch):"
            echo
            sed 's/.*/- `&`/' <<<"$changed"
            echo
          fi
          echo '```'
          nvd --color never diff "$old" "$new" 2>&1 | tail -n +3 | head -n 150
          echo '```'
          echo "</details>"
          echo
        } >"$details/30-host-$host.md"
      done

      # Cluster environments: the apps (top-level directories) that differ.
      for k in $keys; do
        [[ "$k" == k8s-* ]] || continue
        old="$(path "$base" "$k")" new="$(path "$head" "$k")"
        [ "$old" = "$new" ] && continue
        if [ -z "$old" ] || [ -z "$new" ] || ! realise "$old" || ! realise "$new"; then
          echo "- \`''${k#k8s-}\`: changed (not comparable here)" >>"$TMPDIR/k8s"
          continue
        fi
        apps="$(diff -rq "$old" "$new" 2>/dev/null \
          | sed -E "s#^(Files|Only in) ($old|$new)/?##; s#^[: ]*##; s#[/: ].*##" \
          | sort -u | grep . | sed 's/.*/`&`/' | paste -sd ' ' - || true)"
        echo "- \`''${k#k8s-}\`: ''${apps:-changed}" >>"$TMPDIR/k8s"
      done

      # Switch configs: unified diff of generated artifacts when both sides exist.
      switch_diff() {
        local key="$1" order="$2" title="$3" how="$4"
        local old new rc=0 total
        old="$(path "$base" "$key")"
        new="$(path "$head" "$key")"
        [ "$old" = "$new" ] && return 0
        if [ -z "$new" ]; then
          echo "- **$title**: removed." >>"$TMPDIR/infra"
          return 0
        fi
        if [ -z "$old" ]; then
          echo "- **$title**: $how (added in this PR; no base to diff against)." >>"$TMPDIR/infra"
          return 0
        fi
        if ! realise "$old" || ! realise "$new"; then
          echo "- **$title**: $how (diff unavailable: closure not in the store)." >>"$TMPDIR/infra"
          return 0
        fi
        diff -u --label "main" --label "PR" "$old" "$new" >"$TMPDIR/diff-$key" || rc=$?
        if [ "$rc" = 0 ]; then
          return 0
        elif [ "$rc" != 1 ]; then
          echo "- **$title**: $how (diff failed)." >>"$TMPDIR/infra"
          return 0
        fi
        echo "- **$title**: $how." >>"$TMPDIR/infra"
        total="$(wc -l <"$TMPDIR/diff-$key")"
        {
          echo "<details><summary>$title diff (generated, $total line(s))</summary>"
          echo
          echo '```diff'
          head -n 300 "$TMPDIR/diff-$key"
          if [ "$total" -gt 300 ]; then
            echo "... ($((total - 300)) more line(s) truncated)"
          fi
          echo '```'
          echo "</details>"
          echo
        } >"$details/$order-$key.md"
      }

      : >"$TMPDIR/infra"
      switch_diff arista-startup-config 20 "Arista (\`arista-7050tx\`)" "\`deploy-arista\` on merge, after approval in grants (live session diff in its log), or \`just arista apply\`"
      switch_diff easysmart-config 21 "Easy Smart (\`tl-sg1024de\`)" "\`deploy-easysmart\` on merge, after approval in grants (live switch diff in its log), or \`just easysmart apply\`"

      tofu_dir="''${DEPLOY_PLAN_TOFU_DIR:-}"
      tofu_order=10
      for stack in cloudflare openbao; do
        if [ -n "$tofu_dir" ] && [ -s "$tofu_dir/$stack.summary.md" ]; then
          cat "$tofu_dir/$stack.summary.md" >>"$TMPDIR/infra"
          echo >>"$TMPDIR/infra"
          if [ -s "$tofu_dir/$stack.details.md" ]; then
            cp "$tofu_dir/$stack.details.md" "$details/$tofu_order-tofu-$stack.md"
          fi
        elif [ -n "$tofu_dir" ] && [ -s "$tofu_dir/$stack.err" ]; then
          err_msg="$(tr '\n' ' ' <"$tofu_dir/$stack.err" | sed 's/  */ /g; s/^ //; s/ $//')"
          printf -- '- **OpenTofu (`%s`)**: **plan failed** — %s (see nixbot effect log).\n' \
            "$stack" "$err_msg" >>"$TMPDIR/infra"
        else
          old="$(path "$base" "tofu-$stack")"
          new="$(path "$head" "tofu-$stack")"
          if [ "$old" != "$new" ]; then
            echo "- **OpenTofu (\`$stack\`)**: stack config changes." >>"$TMPDIR/infra"
          fi
        fi
        tofu_order=$((tofu_order + 1))
      done

      {
        echo
        if [ -s "$TMPDIR/k8s" ]; then
          echo "**Kubernetes** (bootstrap environments apply on the nodes; day-2 ones render on merge, Argo CD syncs):"
          echo
          cat "$TMPDIR/k8s"
          echo
        fi
        if [ -s "$TMPDIR/infra" ]; then
          cat "$TMPDIR/infra"
          echo
        fi
      } >>"$body"

      # Keep each <details> block whole so no tag or fence is left open.
      cat "$body"
      used=$(wc -c <"$body")
      omitted=0
      for f in "$details"/*.md; do
        [ -e "$f" ] || continue
        sz=$(wc -c <"$f")
        if [ $((used + sz + 80)) -le "$budget" ]; then
          cat "$f"
          used=$((used + sz))
        else
          omitted=$((omitted + 1))
        fi
      done
      if [ "$omitted" -gt 0 ]; then
        echo "_''${omitted} detail section(s) left out: too long for a comment._"
      fi
    '';
  };
}
