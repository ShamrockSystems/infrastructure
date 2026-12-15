# deploy-plan: what merging a pull request would deploy, as the markdown of
# the PR comment the `deploy-plan` event effect posts (./effects.nix, P5
# step 4 of the plan). This is what the operator reads before approving.
#
#   deploy-plan <base.json> <head.json> <modes.json>
#
# base.json and head.json map CI's check names (./ci.nix: host-<name>,
# k8s-<env>, arista-startup-config, tofu-cloudflare) to their store paths,
# for main and for the PR head; the effect takes both from nixbot's API,
# so nothing is evaluated here. modes.json maps a host to how it gets the
# change: "ci" (deployed on merge), "chain" (the hellebores, one at a time
# with the safe switch), "safe" (on merge with the safe switch: the Pis,
# herdr), "self" (nixbot: on merge, switched by itself once CI is idle),
# anything else is said as is ("manual").
# $DEPLOY_PLAN_BASE / $DEPLOY_PLAN_HEAD describe the two sides in the header.
#
# Per host that changes: how it is deployed, reboot needed (kernel, initrd
# or modules differ), the systemd units whose files change (each is
# restarted or reloaded by the switch, unless it opts out), with the ones
# that matter called out, and `nvd diff` of the closures. Per cluster
# environment: the apps whose manifests change. The switch config and the
# Cloudflare stack: changed or not, both applied by hand.
#
# Comparing against main's newest green build, not the PR's merge base: a
# PR behind main also shows main's newer changes, reversed. The header says
# which commit it compared against.
{ inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
in
{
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

      details="$TMPDIR/details.md"
      : >"$details"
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
        } >>"$details"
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

      {
        echo
        if [ -s "$TMPDIR/k8s" ]; then
          echo "**Kubernetes** (bootstrap environments apply on the nodes; day-2 ones render on merge, Argo CD syncs):"
          echo
          cat "$TMPDIR/k8s"
          echo
        fi
        for k in arista-startup-config tofu-cloudflare; do
          if [ "$(path "$base" "$k")" != "$(path "$head" "$k")" ]; then
            case "$k" in
              arista-startup-config) echo "- **Arista switch config changes**: \`deploy-arista\` (Run now in nixbot, schedule \`manual\`), or \`just arista apply\`." ;;
              tofu-cloudflare) echo "- **Cloudflare stack changes**: \`tofu apply\` by hand." ;;
            esac
          fi
        done
        echo
      } >>"$body"

      # Too long for one comment: the per-host details go, whole, so no
      # <details> or code block is left open.
      cat "$body"
      if [ $(($(wc -c <"$body") + $(wc -c <"$details"))) -le "$budget" ]; then
        cat "$details"
      else
        echo "_Per-host details left out: too long for a comment._"
      fi
    '';
  };
}
