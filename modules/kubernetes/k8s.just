# Kubernetes, operator side: `just k8s <recipe>`. A cluster's CAs live in
# secrets/clusters/<cluster>.yaml and every node issues its own certificates
# from them (./node/pki.nix). These recipes are the parts that need a CA key
# off the cluster, so they run on the workstation, with the operator age key.
# See ./_pki-tool.nix.

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../.."

# Create a cluster's CAs and service-account key, once, into sops. Refuses to
# replace existing ones.
pki-init cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- init {{cluster}}

# An admin kubeconfig for a person, to ~/.kube/<cluster>-<name>.yaml.
kubeconfig name cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- kubeconfig {{cluster}} {{name}}

# The coding agents' admin kubeconfig, into secrets/hosts/dandelion0.yaml for
# herdr. Deliver it with `just switch dandelion0`, which restarts herdr.
agent-kubeconfig cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- agent-kubeconfig {{cluster}}

# Push a cluster's rendered day-2 environment (HEAD) to its attic cache
# (./apps/nix-cache.nix), as `render` does before committing. For after the
# cache was down, or before a render once the cache first exists.
cache-push cluster="hellebore":
    #!/usr/bin/env bash
    set -euo pipefail
    rev="$(git rev-parse HEAD)"
    env="$(nix build --no-link --print-out-paths \
      "git+file://$PWD?rev=$rev#nixidyEnvs.x86_64-linux.{{cluster}}.environmentPackage")"
    nix run "git+file://$PWD?rev=$rev#nix-cache-push" -- {{cluster}} "$env"

# Render a cluster's day-2 (`k8s`) environment into the `manifests` branch,
# where Argo CD syncs it from: one directory per cluster, replaced whole, one
# commit per render naming the main commit it came from. Fast-forward only.
#
# Renders what is committed, not the working tree, so the branch always names
# a revision someone can check out; commit (and push) first. Pass --dry-run
# to build and show the diff without committing or pushing. Pass --no-push
# to skip the cache push, only when the cache itself is what the render
# fixes; then run `just k8s cache-push` once Argo has synced.
render cluster="hellebore" *flags:
    #!/usr/bin/env bash
    set -euo pipefail
    dry=0; push=1
    for flag in {{flags}}; do
      case "$flag" in
        --dry-run) dry=1 ;;
        --no-push) push=0 ;;
        *) echo "error: unknown flag $flag" >&2; exit 2 ;;
      esac
    done
    rev="$(git rev-parse HEAD)"
    if [ -n "$(git status --porcelain)" ]; then
      echo "warning: the working tree is dirty; rendering HEAD ($rev), not it" >&2
    fi
    env="$(nix build --no-link --print-out-paths \
      "git+file://$PWD?rev=$rev#nixidyEnvs.x86_64-linux.{{cluster}}.environmentPackage")"

    # Every store path the manifests name (day-2 Nix images) goes to the
    # cluster's cache before Argo can see them: a pod whose image is not
    # there sits in ImagePullBackOff. Needs kubectl access to the cluster.
    if [ "$dry" = 0 ] && [ "$push" = 1 ]; then
      nix run "git+file://$PWD?rev=$rev#nix-cache-push" -- {{cluster}} "$env"
    fi

    wt="$(mktemp -d)"
    trap 'git worktree remove --force "$wt" >/dev/null 2>&1 || true; rm -rf "$wt"' EXIT
    git fetch --quiet origin
    if git rev-parse --verify --quiet origin/manifests >/dev/null; then
      git worktree add --quiet --detach "$wt" origin/manifests
    else
      # First render: an orphan branch, so it shares no history with main.
      git worktree add --quiet --orphan -b manifests "$wt"
    fi

    rm -rf "${wt:?}/{{cluster}}"
    cp -rL "$env" "$wt/{{cluster}}"
    chmod -R u+w "$wt/{{cluster}}"

    cd "$wt"
    git add -A "{{cluster}}"
    if git diff --cached --quiet; then
      echo "{{cluster}}: manifests already match $rev"
      exit 0
    fi
    git diff --cached --stat
    if [ "$dry" = 1 ]; then
      git diff --cached
      exit 0
    fi
    git commit --quiet -m "Render {{cluster}} from $(git -C "$OLDPWD" log -1 --format='%h %s' "$rev")"
    git push --quiet origin HEAD:manifests
    echo "{{cluster}}: pushed $(git rev-parse --short HEAD) to manifests"
