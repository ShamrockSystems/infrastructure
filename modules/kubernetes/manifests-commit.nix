# `k8s-manifests-commit`: the half of a day-2 render that writes git, shared
# by its two callers so they cannot drift:
#
#   just k8s render            (./k8s.just) the operator, by hand
#   ci k8s-render-<cluster>    (../ci/effects.nix) nixbot, on every push to
#                              main, as the Shamrock CI app
#
#   k8s-manifests-commit [--dry-run] <cluster> <environment> <source rev>
#
# Run inside a clone of this repository whose `origin` it may push to. It
# replaces `<cluster>/` on the orphan `manifests` branch (which Argo CD syncs,
# ./clusters.nix) with the rendered environment, commits it as "Render
# <cluster> from <rev's %h %s>", and pushes, fast-forward only. A render that
# changes nothing commits nothing. --dry-run prints the diff instead.
#
# Fast-forward only is what keeps the two callers safe side by side: whichever
# pushes second fails and is re-run, it never overwrites the other.
#
# Pushing the environment's Nix images to the cluster's cache is the caller's
# job (each has its own credential for it), and must happen first: a pod
# whose image is not in the cache sits in ImagePullBackOff.
{ inputs, ... }:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
in
{
  flake.packages.x86_64-linux.k8s-manifests-commit = pkgs.writeShellApplication {
    name = "k8s-manifests-commit";
    runtimeInputs = with pkgs; [
      git
      coreutils
    ];
    text = ''
      dry=0
      if [ "''${1:-}" = --dry-run ]; then dry=1; shift; fi
      usage="usage: k8s-manifests-commit [--dry-run] <cluster> <environment> <source rev>"
      cluster="''${1:?$usage}"
      env="''${2:?$usage}"
      rev="''${3:?$usage}"
      subject="$(git log -1 --format='%h %s' "$rev")"

      wt="$(mktemp -d)"
      trap 'git worktree remove --force "$wt" >/dev/null 2>&1 || true; rm -rf "$wt"' EXIT
      git fetch --quiet origin
      if git rev-parse --verify --quiet origin/manifests >/dev/null; then
        git worktree add --quiet --detach "$wt" origin/manifests
      else
        # First render: an orphan branch, so it shares no history with main.
        git worktree add --quiet --orphan -b manifests "$wt"
      fi

      rm -rf "''${wt:?}/$cluster"
      cp -rL "$env" "$wt/$cluster"
      chmod -R u+w "$wt/$cluster"

      cd "$wt"
      git add -A "$cluster"
      if git diff --cached --quiet; then
        echo "$cluster: manifests already match $subject"
        exit 0
      fi
      git diff --cached --stat
      if [ "$dry" = 1 ]; then
        git diff --cached
        exit 0
      fi
      git commit --quiet -m "Render $cluster from $subject"
      git push --quiet origin HEAD:manifests
      echo "$cluster: pushed $(git rev-parse --short HEAD) to manifests"
    '';
  };
}
