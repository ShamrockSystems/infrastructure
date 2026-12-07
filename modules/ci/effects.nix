# CI's effects: what nixbot (../hosts/nixbot/) does after a push to main has
# built green, as the flake's `herculesCI` output (nixbot follows Hercules
# CI's effects; docs/EFFECTS.md at the pinned nixbot revision).
#
# P5 of the plan, one effect at a time, safest first:
#
#   k8s-render-<cluster>  per cluster with a day-2 environment: push the
#                         environment's closure (its Nix images) to the
#                         cluster's attic cache, then commit it to the
#                         `manifests` branch, which Argo CD syncs. What
#                         `just k8s render` does by hand, with the same
#                         git half (../kubernetes/manifests-commit.nix).
#
# Host deploys come later, each behind its own decision (see the plan).
#
# When effects run: nixbot runs `onPush` effects only for the default branch
# (nixbot.toml, read from main, says no pull request effects), after every
# check built. A pull request still builds each effect's inputs and evaluates
# it ("Effect checks"), so a PR that breaks an effect is red before merge.
# The runIf below also keeps them off tags.
#
# Trust: an effect runs whatever main says, so a push to main is a deploy.
# For the render that adds nothing new: whoever can push main (the
# operator, and the agents' app while main is unprotected) could already run
# `just k8s render`, since herdr holds cluster-admin.
#
# The render:
#   - lock "manifests": renders of successive pushes go out in push order
#     and never race each other for the branch. A by-hand render racing it
#     fails its push (fast-forward only) and is simply run again.
#   - when.changed on the environment: a push that changes nothing in the
#     cluster's manifests skips the effect ("unchanged since build #N").
#   - attic push with nixbot's standing token (the uploaders' one, from the
#     effects secrets file in ../hosts/nixbot/nixbot.nix). The uploaders
#     would push the environment anyway, but asynchronously: the effect must
#     not commit manifests before their images are in the cache, so it
#     pushes them itself (already-present paths cost one query each).
#   - checkout = true: nixbot clones the repository at the pushed commit,
#     with `origin` carrying the Shamrock CI app's installation token
#     (contents: write), which is what pushes `manifests`. The commit's
#     author is the app's bot user.
{
  config,
  inputs,
  ipam,
  keys,
  lib,
  ...
}:
let
  pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  inherit (inputs.nixbot.lib.effects { inherit pkgs; }) mkEffect runIf;
  nixCache = import ../kubernetes/apps/_nix-cache-client.nix { inherit keys; };
  packages = config.flake.packages.x86_64-linux;
  envs = config.flake.nixidyEnvs.x86_64-linux;

  # The Shamrock CI app's bot user (GET /users/shamrock-ci[bot]).
  ciAuthor = {
    name = "shamrock-ci[bot]";
    email = "365827139+shamrock-ci[bot]@users.noreply.github.com";
  };

  # Clusters with a day-2 environment (`<cluster>`, beside
  # `<cluster>-bootstrap`, which every node applies itself).
  renderable = lib.filterAttrs (name: _: envs ? ${name}) ipam.kubernetes.clusters;

  render =
    cluster:
    let
      env = envs.${cluster.name}.environmentPackage;
    in
    mkEffect {
      name = "k8s-render-${cluster.name}";
      lock = "manifests";
      when.changed.environment = "${env}";
      checkout = true;
      secretsMap.attic = "attic";
      inputs = [
        pkgs.attic-client
        pkgs.jq
        packages.k8s-manifests-commit
      ];
      effectScript = ''
        token="$(readSecretString attic .token)"
        export XDG_CONFIG_HOME="$TMPDIR/xdg"
        mkdir -p "$XDG_CONFIG_HOME/attic"
        (
          umask 077
          cat >"$XDG_CONFIG_HOME/attic/config.toml" <<EOF
        default-server = "shamrock"
        [servers.shamrock]
        endpoint = "${nixCache.endpoint cluster}"
        token = "$token"
        EOF
        )
        unset token
        attic push "shamrock:${cluster.name}" ${env}
        rm -rf "$XDG_CONFIG_HOME"

        export GIT_AUTHOR_NAME=${lib.escapeShellArg ciAuthor.name}
        export GIT_AUTHOR_EMAIL=${lib.escapeShellArg ciAuthor.email}
        export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME"
        export GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"
        k8s-manifests-commit ${cluster.name} ${env} HEAD
      '';
    };
in
{
  flake.herculesCI =
    { primaryRepo, ... }:
    {
      onPush.default.outputs.effects = lib.mapAttrs' (
        name: cluster:
        lib.nameValuePair "k8s-render-${name}" (
          runIf (primaryRepo.branch == "main" && primaryRepo.tag == null) (render cluster)
        )
      ) renderable;
    };
}
