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
#   deploy-<host>         per host with the deploy-target aspect
#                         (../aspects/deploy-target.nix) and a known
#                         address: push its system to attic, copy the
#                         closure to the host as `deploy`, and switch it
#                         there through `shamrock-switch`. So far vm-canary,
#                         the x86_64 cloud VMs and dandelion0. The hellebores
#                         come next, with their drain sequence; greennet and
#                         the Pis need a path through greennet.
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

  # Push a closure to a cluster's cache with nixbot's standing token (the
  # effects secret `attic`). The token never reaches the log or the store.
  atticPush = cluster: path: ''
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
    attic push "shamrock:${cluster.name}" ${path}
    rm -rf "$XDG_CONFIG_HOME"
  '';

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
        ${atticPush cluster env}
        export GIT_AUTHOR_NAME=${lib.escapeShellArg ciAuthor.name}
        export GIT_AUTHOR_EMAIL=${lib.escapeShellArg ciAuthor.email}
        export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME"
        export GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"
        k8s-manifests-commit ${cluster.name} ${env} HEAD
      '';
    };

  # --- Deploys -------------------------------------------------------------
  # Hosts CI deploys: those whose system has the `deploy` user (the
  # deploy-target aspect, once keys.nixbotDeploy is set) and that nixbot
  # builds (x86_64 only, until there is an aarch64 builder). Each needs an
  # address below; a deploy target without one fails evaluation rather than
  # being skipped quietly.
  hellebore = ipam.kubernetes.clusters.hellebore;
  serviceNet = ipam.networks.${hellebore.networks.service};
  denHosts = config.den.hosts.x86_64-linux;
  addressOf =
    name:
    if ipam.cloud ? ${name} then
      ipam.cloud.${name}
    # A KubeVirt VM's ssh Service (../kubernetes/apps/kubevirt-vms.nix),
    # by its in-cluster name; nixbot's VM uses the cluster's DNS.
    else if denHosts.${name}.kubevirt.services.ssh or null != null then
      "${name}-ssh.${denHosts.${name}.kubevirt.namespace}.svc.${hellebore.domain}"
    # A host on the cluster's service network (dandelion0), straight from
    # nixbot's VM: no hop through greennet, which only the hosts behind its
    # firewall need (decided with the operator, 2026-12-07).
    else if lib.any (s: s.hostname == name) (serviceNet.statics or [ ]) then
      (ipam.staticByName serviceNet name).ipAddress
    else
      throw "effects.nix: ${name} has the deploy-target aspect but no address CI can reach";

  deployable = lib.filterAttrs (
    _: c: c.pkgs.stdenv.hostPlatform.system == "x86_64-linux" && c.config.users.users ? deploy
  ) config.flake.nixosConfigurations;

  deploy =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
      knownHosts = pkgs.writeText "known_hosts-${name}" "${name} ${keys.hostKeys.${name}}\n";
      substituter = nixCache.substituter hellebore;
    in
    mkEffect {
      name = "deploy-${name}";
      lock = "deploy-${name}";
      when.changed.system = "${toplevel}";
      secretsMap = {
        attic = "attic";
        deploy = "deploy";
      };
      inputs = with pkgs; [
        attic-client
        coreutils
        curl
        findutils
        gnugrep
        gnused
        jq
        nix
        openssh
      ];
      effectScript = ''
        ${atticPush hellebore toplevel}
        export NIX_CONFIG="experimental-features = nix-command"
        key="$TMPDIR/deploy-key"
        (umask 077; readSecretString deploy .privateKey >"$key")
        export NIX_SSHOPTS="-i $key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=${knownHosts} -o HostKeyAlias=${name} -o ConnectTimeout=20"
        dest="deploy@${addressOf name}"

        # The closure, split by where the host can take each path from with a
        # signature it trusts: attic's copy (our builds, and whatever else
        # attic holds), copied over as is; the rest from cache.nixos.org,
        # which the host substitutes itself (-s). attic can be set to skip
        # paths cache.nixos.org has, so not everything is in it.
        nix path-info -r ${toplevel} >"$TMPDIR/closure"
        : >"$TMPDIR/attic"
        : >"$TMPDIR/upstream"
        while read -r p; do
          h="$(basename "$p" | cut -c1-32)"
          printf '%s %s\n' "$h" "$p"
        done <"$TMPDIR/closure" \
          | xargs -P 16 -L 1 sh -c 'if curl -sf -o /dev/null "${substituter}/$0.narinfo"; then echo "$1" >>"$TMPDIR/attic"; else echo "$1" >>"$TMPDIR/upstream"; fi'
        echo "closure: $(wc -l <"$TMPDIR/closure") paths, $(wc -l <"$TMPDIR/attic") from attic, $(wc -l <"$TMPDIR/upstream") from cache.nixos.org"
        if [ -s "$TMPDIR/upstream" ]; then
          xargs nix copy --substitute-on-destination --from https://cache.nixos.org \
            --to "ssh-ng://$dest" <"$TMPDIR/upstream"
        fi
        xargs nix copy --no-recursive --substitute-on-destination --from ${substituter} \
          --to "ssh-ng://$dest" <"$TMPDIR/attic"

        # shellcheck disable=SC2086
        ssh $NIX_SSHOPTS "$dest" switch ${toplevel}
        rm -f "$key"
      '';
    };
in
{
  flake.herculesCI =
    { primaryRepo, ... }:
    {
      onPush.default.outputs.effects =
        let
          onMain = runIf (primaryRepo.branch == "main" && primaryRepo.tag == null);
        in
        lib.mapAttrs' (
          name: cluster: lib.nameValuePair "k8s-render-${name}" (onMain (render cluster))
        ) renderable
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deploy name c))) deployable;
    };
}
