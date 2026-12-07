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
# `manifests` is cloned fresh (one commit deep) from origin's URL into a
# repository of its own, never checked out from the calling clone's objects:
# nixbot's effect clone comes from its blobless mirror (`--filter=blob:none`)
# with `origin` re-pointed at GitHub, so it holds the branch's commits but not
# their blobs and has no promisor to fetch them from, and `git fetch` brings
# none either, since GitHub sees the commits as present. The first CI run
# died on exactly that ("unable to read sha1 file", 2026-12-07). The URL
# carries the app token in CI; by hand, git's credential helper applies.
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

      url="$(git remote get-url origin)"
      wt="$(mktemp -d)"
      trap 'rm -rf "$wt"' EXIT
      # 2: no such branch. Anything else non-zero (network, auth) is an error,
      # not a reason to start the branch over.
      found=0
      git ls-remote --exit-code --heads "$url" manifests >/dev/null || found=$?
      if [ "$found" = 0 ]; then
        git clone --quiet --depth 1 --single-branch --branch manifests "$url" "$wt"
      elif [ "$found" != 2 ]; then
        echo "k8s-manifests-commit: cannot list origin's branches" >&2
        exit 1
      else
        # First render: an orphan branch, so it shares no history with main.
        git init --quiet --initial-branch manifests "$wt"
        git -C "$wt" remote add origin "$url"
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
