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
#                         there through `shamrock-switch`: vm-canary, the
#                         cloud VMs and dandelion0. The hellebores one
#                         at a time with the safe switch (deployNode below).
#                         The NUT Pis through greennet (deploy-jump), with
#                         the safe switch (deploySafe below). greennet on
#                         an admin's `/deploy greennet` only.
#
#   deploy-plan           (onEvent pull_request) a PR comment with what
#                         merging would deploy, per host and cluster app
#                         (../ci/deploy-plan.nix).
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
  # builds (x86_64, and aarch64 emulated on the hellebores). Each needs an
  # address below; a deploy target without one fails evaluation rather than
  # being skipped quietly.
  hellebore = ipam.kubernetes.clusters.hellebore;
  serviceNet = ipam.networks.${hellebore.networks.service};
  denHosts = config.den.hosts.x86_64-linux;
  addressOf =
    name:
    if ipam.cloud ? ${name} then
      ipam.cloud.${name}
    # The cluster's nodes on their node network, as nixbot reaches them as
    # builders.
    else if lib.elem name hellebore.nodes then
      (ipam.staticByName ipam.networks.${hellebore.networks.node} name).ipAddress
    # A KubeVirt VM's ssh Service (../kubernetes/apps/kubevirt-vms.nix),
    # by its in-cluster name; nixbot's VM uses the cluster's DNS.
    else if denHosts.${name}.kubevirt.services.ssh or null != null then
      "${name}-ssh.${denHosts.${name}.kubevirt.namespace}.svc.${hellebore.domain}"
    # A host on the cluster's service network (dandelion0), straight from
    # nixbot's VM: no hop through greennet, which only the hosts behind its
    # firewall need (decided with the operator, 2026-12-07).
    else if lib.any (s: s.hostname == name) (serviceNet.statics or [ ]) then
      (ipam.staticByName serviceNet name).ipAddress
    # greennet, over CI's own WireGuard overlay to it
    # (../aspects/services/wg-deploy.nix).
    else if name == "greennet" then
      ipam.deployOverlay.greennet
    # The NUT Pis, at their shamrock-power address, through greennet's
    # deploy-jump (viaJump below).
    else if viaJump name then
      (ipam.nodeByName powerNet name).ipAddress
    else
      throw "effects.nix: ${name} has the deploy-target aspect but no address CI can reach";

  # Hosts behind greennet's firewall that CI reaches over wg-deploy and
  # deploy-jump@greennet (../aspects/services/wg-deploy.nix): the NUT Pis.
  # deploy-jump accepts nixbot's deploy key from nixbot's overlay address
  # only, and forwards to the Pis' port 22 only.
  powerNet = ipam.networks.shamrock-power;
  viaJump = name: lib.any (n: n.hostname == name) (powerNet.members ++ powerNet.peers);

  deployable = lib.filterAttrs (
    _: c:
    lib.elem c.pkgs.stdenv.hostPlatform.system [
      "x86_64-linux"
      "aarch64-linux"
    ]
    && c.config.users.users ? deploy
  ) config.flake.nixosConfigurations;

  # Deploy targets CI never deploys on merge, only on an admin's
  # `/deploy <host>` comment (decided with the operator, 2026-12-04):
  # greennet, which everything else's network goes through.
  onCommand = [ "greennet" ];

  substituter = nixCache.substituter hellebore;
  deployInputs = with pkgs; [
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

  # Shell: the deploy key in $key, NIX_SSHOPTS for the host (with the hop
  # through deploy-jump for the Pis), and `remote <command>` for the forced
  # command there (../aspects/deploy-target.nix).
  sshSetup =
    name:
    let
      jump = viaJump name;
      knownHosts = pkgs.writeText "known_hosts-${name}" (
        "${name} ${keys.hostKeys.${name}}\n"
        + lib.optionalString jump "greennet ${keys.hostKeys.greennet}\n"
      );
      sshOpts = "-i $key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=${knownHosts} -o ConnectTimeout=20 -o ServerAliveInterval=15";
    in
    ''
      key="$TMPDIR/deploy-key"
      (umask 077; readSecretString deploy .privateKey >"$key")
      export NIX_SSHOPTS="${sshOpts} -o HostKeyAlias=${name}"
      ${lib.optionalString jump ''
        # Through deploy-jump@greennet, over wg-deploy. A ProxyCommand in a
        # config file: nix splits NIX_SSHOPTS on spaces, so the command
        # can't go there.
        cat >"$TMPDIR/ssh_config-${name}" <<EOF
        Host ${addressOf name}
          ProxyCommand ssh ${sshOpts} -o HostKeyAlias=greennet -W %h:%p deploy-jump@${ipam.deployOverlay.greennet}
        EOF
        NIX_SSHOPTS="$NIX_SSHOPTS -F $TMPDIR/ssh_config-${name}"
      ''}
      dest="deploy@${addressOf name}"
      # shellcheck disable=SC2086
      remote() { ssh $NIX_SSHOPTS "$dest" "$@"; }
    '';

  # Shell for every deploy: push the system to attic, then copy the closure
  # to the host as `deploy` (sshSetup above).
  copySystem =
    name: toplevel:
    let
      # Nothing from cache.nixos.org on the host itself for the Pis: no
      # internet on shamrock-power, so asking would only wait out timeouts.
      # Those paths go through nixbot instead, signatures and all.
      substitute = lib.optionalString (!viaJump name) "--substitute-on-destination";
    in
    ''
      ${atticPush hellebore toplevel}
      export NIX_CONFIG="experimental-features = nix-command"
      ${sshSetup name}

      # The closure, split by where the host can take each path from with a
      # signature it trusts: attic's copy (our builds, and whatever else
      # attic holds), copied over as is; the rest from cache.nixos.org,
      # which the host substitutes itself (-s), or for the Pis, nixbot
      # fetches and copies over. attic can be set to skip paths
      # cache.nixos.org has, so not everything is in it.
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
        xargs nix copy ${substitute} --from https://cache.nixos.org \
          --to "ssh-ng://$dest" <"$TMPDIR/upstream"
      fi
      xargs nix copy --no-recursive ${substitute} --from ${substituter} \
        --to "ssh-ng://$dest" <"$TMPDIR/attic"
    '';

  # Every deploy holds this one lock, so they run one at a time, across
  # builds too (a lock is handed out in build order). Two reasons:
  #   - a node's deploy may live-migrate nixbot's VM, the very place the
  #     effects run, and a migration cuts every connection the VM has open
  #     (its pod IP and node change). Build 23 lost the cloud VMs' ssh
  #     sessions mid-switch that way, 4 s after nixbot moved.
  #   - nixbot claims an effect, and only then instantiates it: unlocked,
  #     seven deploys ran nix-instantiate at once (~2 GiB each) and hit
  #     nixbot.service's MemoryMax. Waiting on the lock costs nothing.
  # The render keeps its own lock ("manifests"), so a migration can still cut
  # one short; it runs first with no dependencies and takes seconds, and a
  # failed push is simply run again.
  # Mind the names: a lock's queue is strict FIFO, and nixbot queues one
  # build's effects in name order. An effect `after` one whose name sorts
  # later, under the same lock, would wait for it forever while blocking it.
  # deploy-hellebore0 -> 1 -> 2 sort in their order.
  deployLock = "deploy";

  # Every host but the cluster's nodes: copy, switch.
  deploy =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
    in
    mkEffect {
      name = "deploy-${name}";
      lock = deployLock;
      when.changed.system = "${toplevel}";
      secretsMap = {
        attic = "attic";
        deploy = "deploy";
      };
      inputs = deployInputs;
      effectScript = ''
        ${copySystem name toplevel}
        remote switch ${toplevel}
        rm -f "$key"
      '';
    };

  # The cluster's nodes, one at a time (decided with the operator,
  # 2026-12-07). Under the deploy lock, in node order, each `after` the one before:
  # a failed node skips the rest, an unchanged one passes straight through.
  #   1. gate, before touching anything: every node Ready, Rook's CephCluster
  #      HEALTH_OK, no VM migration running. No `noout`: with three hosts and
  #      host as the failure domain there is nowhere to recover to, so an OSD
  #      marked out moves nothing, and setting it needs Ceph's admin key.
  #   2. copy, then `dry-activate`: a node already running this system (a
  #      person switched it, e.g. the bootstrap) passes straight through,
  #      with no cordon and no migration. Otherwise it is a dry run of the
  #      switch, through the same path and signature checks.
  #   3. cordon; if nixbot's VM (where this runs) is on the node, migrate it
  #      off and wait. Nothing else moves: a switch restarts the node's
  #      services (kubelet, containerd with KillMode=process, etcd, the API
  #      server), not its pods.
  #   4. `try`: activate, profile and bootloader untouched, with the node's
  #      dead-man timer armed (rollback in 10 minutes unless confirmed).
  #   5. health, up to 10 minutes, two passes in a row 20 s apart: the node
  #      Ready, the API's /readyz (etcd included), no pod on the node unready
  #      that was ready before, and CephCluster HEALTH_OK as Rook checked it
  #      after the switch.
  #   6. healthy: `confirm`, uncordon. Not: `rollback` now, and fail, leaving
  #      the node cordoned for a person to look at. If CI loses the node
  #      entirely, its timer rolls back.
  # Kubernetes access: nixbot's ServiceAccount token, 10 minutes and
  # rotating, in the VM at /run/kubernetes (`kubernetesApi`; RBAC in
  # ../kubernetes/apps/nixbot.nix), read-only in the sandbox.
  nodeNames = hellebore.nodes;
  deployNode =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
      index = lib.lists.findFirstIndex (n: n == name) null nodeNames;
      previous = if index == 0 then null else builtins.elemAt nodeNames (index - 1);
      tokenDir = "/run/kubernetes";
      kubeconfig = pkgs.writeText "kubeconfig-nixbot" (
        builtins.toJSON {
          apiVersion = "v1";
          kind = "Config";
          clusters = [
            {
              name = hellebore.name;
              cluster = {
                server = "https://kubernetes.default.svc.${hellebore.domain}";
                certificate-authority = "${tokenDir}/ca.crt";
              };
            }
          ];
          users = [
            {
              name = "nixbot";
              # Re-read on every request: the kubelet rotates it.
              user.tokenFile = "${tokenDir}/token";
            }
          ];
          contexts = [
            {
              name = "nixbot";
              context = {
                cluster = hellebore.name;
                user = "nixbot";
              };
            }
          ];
          current-context = "nixbot";
        }
      );
    in
    # The lock queue's name order (deployLock above) must match the chain's.
    assert lib.assertMsg (
      previous == null || previous < name
    ) "effects.nix: deploy-${name} sorts before deploy-${previous}, which it runs after";
    mkEffect {
      name = "deploy-${name}";
      lock = deployLock;
      after = lib.optional (previous != null) [
        "default"
        "deploy-${previous}"
      ];
      when.changed.system = "${toplevel}";
      secretsMap = {
        attic = "attic";
        deploy = "deploy";
      };
      inputs = deployInputs ++ [ pkgs.kubectl ];
      effectScript = ''
        export KUBECONFIG=${kubeconfig}
        node=${name}

        notReadyNodes() {
          kubectl get nodes -o json | jq -r '.items[]
            | select(any(.status.conditions[]; .type == "Ready" and .status == "True") | not)
            | .metadata.name'
        }
        cephHealth() {
          kubectl -n rook-ceph get cephcluster -o json \
            | jq -r '.items[0].status.ceph | "\(.health) \(.lastChecked)"'
        }
        # Pods on the node that should be ready and aren't (finished pods
        # don't count), as namespace/name.
        unreadyPods() {
          kubectl get pods -A --field-selector "spec.nodeName=$node" -o json | jq -r '.items[]
            | select(.status.phase == "Running" or .status.phase == "Pending")
            | select(any(.status.conditions[]?; .type == "Ready" and .status == "True") | not)
            | "\(.metadata.namespace)/\(.metadata.name)"' | sort
        }

        echo "--- gate"
        bad="$(notReadyNodes)"
        [ -z "$bad" ] || { echo "not Ready: $bad; not touching $node"; exit 1; }
        read -r health _ <<<"$(cephHealth)"
        [ "$health" = HEALTH_OK ] || { echo "Ceph is $health; not touching $node"; exit 1; }
        running="$(kubectl get vmim -A -o json | jq -r '[.items[] | select(.status.phase != "Succeeded" and .status.phase != "Failed")] | length')"
        [ "$running" = 0 ] || { echo "$running VM migration(s) running; not touching $node"; exit 1; }

        ${copySystem name toplevel}

        # Already running it: nothing to change, so nothing to move or
        # check (the wrapper answers "already active" without activating).
        echo "--- dry-activate"
        if ! remote dry-activate ${toplevel} | tee "$TMPDIR/dry.log"; then
          echo "dry-activate failed; not touching $node"
          exit 1
        fi
        if grep -q "is already active" "$TMPDIR/dry.log"; then
          rm -f "$key"
          exit 0
        fi

        echo "--- cordon $node"
        kubectl cordon "$node"
        if [ "$(kubectl -n ci get vmi nixbot -o jsonpath='{.status.nodeName}')" = "$node" ]; then
          echo "--- nixbot runs on $node: migrating it off"
          mig="$(kubectl -n ci create -o name -f - <<EOF
        apiVersion: kubevirt.io/v1
        kind: VirtualMachineInstanceMigration
        metadata:
          generateName: nixbot-deploy-
        spec:
          vmiName: nixbot
        EOF
        )"
          for _ in $(seq 90); do
            phase="$(kubectl -n ci get "$mig" -o jsonpath='{.status.phase}')"
            [ "$phase" = Succeeded ] && break
            [ "$phase" = Failed ] && { echo "migration failed; uncordoning $node"; kubectl uncordon "$node"; exit 1; }
            sleep 10
          done
          [ "$phase" = Succeeded ] || { echo "migration still $phase after 15 min; uncordoning $node"; kubectl uncordon "$node"; exit 1; }
          echo "nixbot now on $(kubectl -n ci get vmi nixbot -o jsonpath='{.status.nodeName}')"
        fi

        before="$(unreadyPods)"
        since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
        echo "--- try"
        if ! remote try ${toplevel} | tee "$TMPDIR/try.log"; then
          echo "try failed; rolling back"
          remote rollback || echo "rollback unreachable: $node's timer reverts it"
          exit 1
        fi
        # Already running it (a person switched the node to this very
        # system since the dry run, so maybe unsigned and not confirmable):
        # nothing was changed, so nothing to check or confirm.
        if grep -q "is already active" "$TMPDIR/try.log"; then
          kubectl uncordon "$node"
          rm -f "$key"
          exit 0
        fi

        echo "--- health (since $since)"
        healthy() {
          [ -z "$(notReadyNodes)" ] || { echo "  node(s) not Ready: $(notReadyNodes | tr '\n' ' ')"; return 1; }
          [ "$(kubectl get --raw /readyz 2>/dev/null)" = ok ] || { echo "  /readyz not ok"; return 1; }
          new="$(comm -13 <(printf '%s\n' "$before") <(unreadyPods))"
          [ -z "$new" ] || { echo "  newly unready: $(echo "$new" | tr '\n' ' ')"; return 1; }
          read -r health checked <<<"$(cephHealth)"
          [[ "$checked" > "$since" ]] || { echo "  Ceph not re-checked since the switch (last $checked)"; return 1; }
          [ "$health" = HEALTH_OK ] || { echo "  Ceph $health"; return 1; }
        }
        passes=0
        for _ in $(seq 30); do
          if healthy; then
            passes=$((passes + 1))
            [ "$passes" -ge 2 ] && break
          else
            passes=0
          fi
          sleep 20
        done

        if [ "$passes" -ge 2 ]; then
          echo "--- healthy: confirm"
          remote confirm ${toplevel}
          kubectl uncordon "$node"
          grep -h "reboot needed" "$TMPDIR/try.log" || true
          rm -f "$key"
        else
          echo "--- unhealthy after 10 min: rolling back $node (left cordoned)"
          remote rollback || echo "rollback unreachable: $node's timer reverts it"
          rm -f "$key"
          exit 1
        fi
      '';
    };

  # The safe switch, after the copy (shell; `$system`, `remote` and `$key`
  # from copySystem, and `say <message> [lines...]` for the outcome):
  #   1. `dry-activate`: already running it -> say so, done.
  #   2. `try`, dead-man timer armed on the host (rollback in 10 min). The
  #      switch may cut its own ssh session (networkd, the firewall, a
  #      tunnel); then ask again over a fresh one until the new system is
  #      the running one.
  #   3. `health` over fresh connections, two passes in a row 20 s apart,
  #      within 5 minutes: each pass also proves the path CI comes in on.
  #   4. healthy: `confirm`. Not: `rollback` now. CI gone: the timer.
  # Used by greennet's `/deploy` and the Pis' deploys on merge.
  safeSwitch = name: ''
    echo "--- dry-activate"
    if ! remote dry-activate "$system" | tee "$TMPDIR/dry.log"; then
      say "dry run failed, nothing changed. See nixbot's log."
      exit 1
    fi
    if grep -q "is already active" "$TMPDIR/dry.log"; then
      say "already running main's system (\`$(basename "$system")\`)."
      rm -f "$key"
      exit 0
    fi

    echo "--- try"
    if ! remote try "$system" | tee "$TMPDIR/try.log"; then
      echo "--- try's session ended early; asking again"
      active=
      for _ in $(seq 18); do
        sleep 10
        # Refused while the switch still holds the lock; "already
        # active" once it is the running system.
        if out="$(remote dry-activate "$system" 2>&1)"; then
          grep -q "is already active" <<<"$out" && active=1
          break
        fi
        echo "  $(tail -n 1 <<<"$out")"
      done
      if [ -z "$active" ]; then
        remote rollback || echo "rollback unreachable: ${name}'s timer reverts it"
        say "the switch failed and was rolled back (or the host's 10-minute timer will). See nixbot's log."
        exit 1
      fi
    fi

    echo "--- health"
    passes=0
    for _ in $(seq 15); do
      if remote health >"$TMPDIR/health.log" 2>&1; then
        passes=$((passes + 1))
        [ "$passes" -ge 2 ] && break
      else
        passes=0
      fi
      cat "$TMPDIR/health.log"
      sleep 20
    done
    cat "$TMPDIR/health.log"

    if [ "$passes" -ge 2 ]; then
      echo "--- healthy: confirm"
      remote confirm "$system"
      rm -f "$key"
      say "switched to \`$(basename "$system")\` and confirmed." "" \
        '```' "$(cat "$TMPDIR/health.log")" '```' \
        "$(grep -h "reboot needed" "$TMPDIR/try.log" || true)"
    else
      echo "--- unhealthy after 5 min: rolling back"
      remote rollback || echo "rollback unreachable: ${name}'s timer reverts it"
      rm -f "$key"
      say "**unhealthy, rolled back.** Last checks:" "" \
        '```' "$(cat "$TMPDIR/health.log")" '```'
      exit 1
    fi
  '';

  # The NUT Pis on merge, with the safe switch (their health checks are in
  # ../aspects/nut-node.nix): a bad network or tunnel config on a Pi rolls
  # itself back instead of needing someone at the Pi.
  deploySafe =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
    in
    mkEffect {
      name = "deploy-${name}";
      lock = deployLock;
      when.changed.system = "${toplevel}";
      secretsMap = {
        attic = "attic";
        deploy = "deploy";
      };
      inputs = deployInputs;
      effectScript = ''
        say() { printf '%s\n' "${name}: $1" "''${@:2}"; }
        system=${toplevel}

        ${copySystem name toplevel}
        ${safeSwitch name}
      '';
    };

  # --- Deploys on command --------------------------------------------------
  # `/deploy <host>` as a pull request comment by a repository admin
  # (nixbot ignores bots, so the agents' app can't), for the hosts in
  # onCommand. An event effect: evaluated from main, so it deploys main's
  # system whatever PR the comment is on; its result goes back as a comment
  # there. The safe switch (safeSwitch above), with the checks on the host
  # itself (shamrock.deployTarget.healthCheck, ../hosts/greennet/deploy.nix).
  deployOnCommand =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
    in
    mkEffect {
      name = "deploy-${name}";
      when = {
        commands = [ "deploy" ];
        permission = "admin";
      };
      lock = deployLock;
      secretsMap = {
        attic = "attic";
        deploy = "deploy";
      };
      inputs = deployInputs;
      effectScript = ''
        # nixbot-pr-comment's API, on the loopback (see the deploy plan).
        export NIXBOT_API_URL=${nixbotLocal}
        report() { printf '%s\n' "$@" | nixbot-pr-comment || true; }
        if [ "''${NIXBOT_COMMAND_ARGS:-}" != ${name} ]; then
          echo "/deploy ''${NIXBOT_COMMAND_ARGS:-}: not for ${name}"
          exit 0
        fi
        system=${toplevel}

        # The safe switch's messages go back as a PR comment.
        say() { report "\`/deploy ${name}\`: $1" "''${@:2}"; }

        ${copySystem name toplevel}
        ${safeSwitch name}
      '';
    };

  # --- Reboots --------------------------------------------------------------
  # Deploys never reboot (../aspects/deploy-target.nix); they print "reboot
  # needed" into a log nobody reads. After a push's deploys, ask every
  # deploy target (`status` over the deploy key: read-only, no sudo) and, if
  # any has a reboot pending, is running a system that isn't its boot
  # default, or can't be reached, comment on the merged pull request (a
  # direct push: on the commit), so it lands in the operator's
  # notifications. A pending reboot is mentioned again on every merge that
  # changes a system, until someone reboots. Nothing pending: no comment.
  #   - lock "deploy", and a name that sorts after every deploy's: the
  #     lock's queue is filled in name order, so this runs after them all.
  #   - when.changed on every target's system: only when something deployed.
  #   - checkout = true, for the Shamrock CI app's installation token on
  #     the clone's `origin` (what nixbot gives push effects to talk to the
  #     forge); pull requests: write covers the comment.
  # nixbot itself isn't asked: it is not a deploy target (switched by hand),
  # and this runs inside it.
  rebootTargets = lib.attrNames deployable;
  rebootStatus =
    assert lib.assertMsg (lib.all (
      n: "deploy-${n}" < "reboot-status"
    ) rebootTargets) "effects.nix: reboot-status must sort after every deploy (lock queue order)";
    mkEffect {
      name = "reboot-status";
      lock = deployLock;
      when.changed.systems = builtins.hashString "sha256" (
        builtins.unsafeDiscardStringContext (
          lib.concatMapStringsSep " " (n: "${deployable.${n}.config.system.build.toplevel}") rebootTargets
        )
      );
      checkout = true;
      secretsMap.deploy = "deploy";
      inputs = deployInputs ++ [ pkgs.git ];
      effectScript = ''
        : >"$TMPDIR/rows"
        ${lib.concatMapStrings (name: ''
          echo "--- ${name}"
          ${sshSetup name}
          if out="$(remote status 2>&1)"; then
            echo "$out"
            if grep -q '^reboot: yes' <<<"$out"; then
              printf '| `%s` | reboot pending: %s; %s |\n' ${name} \
                "$(sed -n 's/^reboot: yes (changed: *\(.*\))$/\1/p' <<<"$out")" \
                "$(sed -n 's/^booted: //p' <<<"$out")" >>"$TMPDIR/rows"
            fi
            if grep -q '^unconfirmed: ' <<<"$out"; then
              printf '| `%s` | %s |\n' ${name} "$(sed -n 's/^unconfirmed: //p' <<<"$out")" >>"$TMPDIR/rows"
            fi
          else
            echo "$out"
            printf '| `%s` | unreachable: %s |\n' ${name} "$(tail -n 1 <<<"$out" | tr '|' '/')" >>"$TMPDIR/rows"
          fi
        '') rebootTargets}
        rm -f "$key"

        if [ ! -s "$TMPDIR/rows" ]; then
          echo "--- nothing pending"
          exit 0
        fi

        rev="$(git rev-parse HEAD)"
        origin="$(git remote get-url origin)"
        token="$(sed -E 's#^https://[^:/]+:([^@]+)@.*#\1#' <<<"$origin")"
        repo="$(sed -E 's#^https://[^/]+/([^/]+/[^/.]+)(\.git)?$#\1#' <<<"$origin")"
        gh() {
          curl -fsS --max-time 60 -H "Authorization: Bearer $token" \
            -H "Accept: application/vnd.github+json" "https://api.github.com/repos/$repo$1" "''${@:2}"
        }
        {
          echo "### After deploying \`''${rev:0:7}\`"
          echo
          echo "Deploys never reboot. Still to do by hand:"
          echo
          echo "| Host | |"
          echo "|---|---|"
          cat "$TMPDIR/rows"
          echo
          echo "<!-- nixbot:reboot-status -->"
        } >"$TMPDIR/body.md"
        cat "$TMPDIR/body.md"
        pr="$(gh "/commits/$rev/pulls" | jq -r '[.[] | select(.merged_at != null)][0].number // empty')"
        if [ -n "$pr" ]; then
          jq -n --rawfile b "$TMPDIR/body.md" '{ body: $b }' | gh "/issues/$pr/comments" -X POST --data-binary @- >/dev/null
          echo "--- commented on #$pr"
        else
          jq -n --rawfile b "$TMPDIR/body.md" '{ body: $b }' | gh "/commits/$rev/comments" -X POST --data-binary @- >/dev/null
          echo "--- commented on $rev"
        fi
        unset token
      '';
    };

  # --- Deploy plan ---------------------------------------------------------
  # P5 step 4: on every pull request that builds green, a comment saying
  # what merging it would deploy (../ci/deploy-plan.nix renders it), edited
  # in place on each new push. An event effect: always evaluated from main,
  # whatever the PR changes, and it runs nothing from the PR. It reads both
  # sides' output paths from nixbot's own API (the PR's green build and
  # main's newest green one), so it evaluates nothing itself; a fresh
  # evaluation of every host would take ~6 GiB twice.
  #
  # nixbot's API is reached on the VM's loopback, not at its public URL
  # (which effects are given): that is behind Cloudflare Access, and only
  # the webhook path bypasses it. nixbot-pr-comment uses the same base.
  # nginx's port 80, the one the Gateway uses: nixbot itself listens only on
  # a Unix socket (/run/nixbot/web.sock) when nginx fronts it, which the
  # sandbox doesn't see and nixbot-pr-comment can't use (the first run
  # failed on 127.0.0.1:8010, 2026-12-07).
  # The API needs a user's token (secrets `nixbot-api`, from
  # ../hosts/nixbot/nixbot.nix); nixbot's task token only covers comments
  # and state. Without it the effect fails, saying so.
  nixbotLocal = "http://127.0.0.1";
  repoApi = "${nixbotLocal}/api/repos/github/ShamrockSystems/infrastructure";
  # How each host gets a change, for the plan's table.
  deployModes = pkgs.writeText "deploy-modes.json" (
    builtins.toJSON (
      lib.mapAttrs (
        name: _:
        if lib.elem name nodeNames then
          "chain"
        else if viaJump name then
          "safe"
        else if lib.elem name onCommand then
          "/deploy ${name}"
        else
          "ci"
      ) deployable
    )
  );
  deployPlan = mkEffect {
    name = "deploy-plan";
    when.branches = [ "main" ];
    secretsMap.nixbot-api = "nixbot-api";
    inputs = [
      packages.deploy-plan
      pkgs.coreutils
      pkgs.curl
      pkgs.jq
    ];
    effectScript = ''
      export NIXBOT_API_URL=${nixbotLocal}
      token="$(readSecretString nixbot-api .token)" || {
        echo "no nixbot API token (secret nixbot-api-token in nixbot.yaml)" >&2
        exit 1
      }
      api() { curl -fsS --max-time 60 -H "Authorization: Bearer $token" "${repoApi}$1"; }
      # checks.x86_64-linux.<name> -> its out path, for one build.
      outputs() {
        api "/builds/$1" | jq '[.attributes[]
          | select((.outputs.out // null) != null)
          | { key: (.attr | sub(".*\\."; "")), value: .outputs.out }] | from_entries'
      }

      prBuild="$(jq -r .build.number "$NIXBOT_EVENT_JSON")"
      prRev="$(jq -r .build.rev "$NIXBOT_EVENT_JSON")"
      main="$(api "/builds?branch=main&status=succeeded" \
        | jq -c '[.items[] | select(.pr_number == null)][0]')"
      mainBuild="$(jq -r .number <<<"$main")"
      mainRev="$(jq -r .commit_sha <<<"$main")"
      outputs "$mainBuild" >"$TMPDIR/base.json"
      outputs "$prBuild" >"$TMPDIR/head.json"
      echo "main: build $mainBuild ($mainRev), $(jq length "$TMPDIR/base.json") outputs"
      echo "PR #$NIXBOT_PR_NUMBER: build $prBuild ($prRev), $(jq length "$TMPDIR/head.json") outputs"
      unset token

      export DEPLOY_PLAN_BASE="''${mainRev:0:7} (build $mainBuild)"
      export DEPLOY_PLAN_HEAD="''${prRev:0:7} (build $prBuild)"
      deploy-plan "$TMPDIR/base.json" "$TMPDIR/head.json" ${deployModes} >"$TMPDIR/plan.md"
      cat "$TMPDIR/plan.md"
      nixbot-pr-comment --replace-marker deploy-plan <"$TMPDIR/plan.md"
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
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deploy name c))) (
          lib.filterAttrs (name: _: !lib.elem name (nodeNames ++ onCommand) && !viaJump name) deployable
        )
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deploySafe name c))) (
          lib.filterAttrs (name: _: viaJump name) deployable
        )
        // {
          reboot-status = onMain rebootStatus;
        }
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deployNode name c))) (
          lib.filterAttrs (name: _: lib.elem name nodeNames) deployable
        );

      onEvent.pull_request.deploy-plan = deployPlan;
      onEvent.comment = lib.mapAttrs' (
        name: c: lib.nameValuePair "deploy-${name}" (deployOnCommand name c)
      ) (lib.filterAttrs (name: _: lib.elem name onCommand) deployable);
    };
}
