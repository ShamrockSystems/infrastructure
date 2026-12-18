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
#                         the safe switch (deploySafe below), and herdr
#                         the same way. nixbot itself by scheduling a
#                         switch it makes on its own once CI is idle
#                         (deploySelf below). greennet once the operator
#                         approves it in grants (deployApproved below).
#
#   deploy-plan           (onEvent pull_request) a PR comment with what
#                         merging would deploy: hosts, cluster apps, switch
#                         config diffs, and read-only OpenTofu plans
#                         (../ci/deploy-plan.nix, ../ci/_tofu-pr-plan.py).
#
#   tofu-apply-cloudflare (onPush main when config changes, and manual Run now)
#                         plan read-only, classify safe vs privileged changes,
#                         auto-apply DNS/zone-setting additions/updates or wait
#                         up to 1 h for grants approval before applying the
#                         saved plan (../ci/tofu-apply.nix, ../ci/_tofu-apply.py).
#
# When effects run: nixbot runs `onPush` effects only for the default branch
# (nixbot.toml, read from main, says no pull request effects), after every
# check built. A pull request still builds each effect's inputs and evaluates
# it ("Effect checks"), so a PR that breaks an effect is red before merge.
# The runIf below also keeps them off tags.
#
# Trust: an effect runs whatever main says, so a push to main is a deploy.
# main is protected by the ruleset and merge queue (operator approval before
# enqueue, no bypass actors), so only reviewed merges reach effects. The
# render adds nothing new: whoever can land a merge to main could already run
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
  inherit (inputs.nixbot.lib.effects { inherit pkgs; }) runIf;
  # Every effect is built on nixbot itself, never a remote builder, and
  # never looked up in a cache. Nix never builds an effect derivation as
  # such, but nixbot builds two trivial ones made from it: on every PR, the
  # effect checks' `inputDerivation-<effect>` (all its inputs, to show the
  # effect would run), and at run time `nix develop`'s `<effect>-env`. Both
  # copy the effect's environment, so these two attributes carry over.
  # Before, each went to a hellebore over ssh-ng with whatever inputs it
  # lacked (up to 54 paths), after querying both caches for a path no
  # cache will ever hold: PR #63's 16 checks took 2 minutes, one after
  # another, 3-14 s each (2026-12-10). nixbot has every input already.
  mkEffect =
    args:
    (inputs.nixbot.lib.effects { inherit pkgs; }).mkEffect (
      args
      // {
        preferLocalBuild = true;
        allowSubstitutes = false;
      }
    );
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
    # nixbot itself: the effect's sandbox shares the VM's loopback (as
    # nixbotLocal does), so its own sshd, with no Service or policy.
    else if lib.elem name selfHosts then
      "127.0.0.1"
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

  # Inspect the resolved den aspect tree instead of `nixosConfigurations.*.config`
  # so callers that only need host names or a subset of hosts (deploy-modes,
  # `onSchedule.manual`) don't force NixOS evaluation for all 16 hosts.
  deployableHosts =
    if keys.nixbotDeploy == null && keys.deployCa == null then
      { }
    else
      lib.filterAttrs (_: h: h.hasAspect config.den.aspects.deploy-target) (
        (config.den.hosts.x86_64-linux or { }) // (config.den.hosts.aarch64-linux or { })
      );
  deployable = lib.mapAttrs (name: _: config.flake.nixosConfigurations.${name}) deployableHosts;

  # Deploy targets CI deploys only once the operator approves it in grants,
  # on merge or by "Run now" (deployApproved below): greennet, which
  # everything else's network goes through. "Run now" alone until
  # 2026-12-16 (decided with the operator, 2026-12-04 and 2026-12-09); the
  # list lives with the deploy CA, whose approval-only roles it names.
  approvedHosts = deployCa.approvedHosts;

  # Deployed on merge with the safe switch (deploySafe below), beside the
  # Pis: herdr, where the agents work (2026-12-15). A switch there never
  # touches their sessions (herdr-core lives under user@1000.service, which
  # NixOS never restarts), so the risk is the network: a bad networkd,
  # wg-herdr or sshd change would cut the agents and the operator off, and
  # its health checks (../hosts/herdr/herdr.nix) roll that back by itself.
  safeHosts = [ "herdr" ];

  # The host CI runs on (deploySelf below).
  selfHosts = [ "nixbot" ];

  substituter = nixCache.substituter hellebore;

  # --- The deploy SSH CA ----------------------------------------------------
  # With keys.deployCa set, deploys log in with a 10-minute certificate from
  # OpenBao (./deploy-ca.nix) instead of, then beside, the static key:
  # sshSetup makes a fresh ed25519 key per run, and `ssh` on the effect's
  # PATH is this wrapper, so every connection (remote, nix copy's, the
  # ProxyCommand's, arista-deploy's) first renews the certificate when it
  # is 4 minutes old: nixbot ID token (audience below) -> OpenBao jwt login
  # -> sign the same public key for this effect's principals. A run's
  # connections are minutes apart (a hellebore's health wait is 10
  # minutes), so one certificate can't cover a deploy; an established
  # connection outlives its certificate.
  # The token never reaches argv or the log: jq builds request bodies from
  # the environment and curl reads its header from a 0600 file.
  # Until the static key goes (keys.nixbotDeploy null), OpenBao failing is
  # a warning: ssh also offers the static key. A failure is remembered for 4
  # minutes, so a down OpenBao doesn't delay every connection.
  # The ID token comes over the VM's loopback (nixbotLocal, as deploy-plan's
  # API calls do), not the URL nixbot hands effects: that is the public
  # one, behind Cloudflare Access, which answered with a login redirect.
  # The first round on certificates (#60, 2026-12-10) never reached OpenBao
  # for that reason, and said nothing: its first ssh ran under `nix copy`,
  # which shows ssh's stderr only when the connection fails, and the
  # static key carried every login. So sshSetup now fetches the certificate
  # once up front, where the log shows the outcome (`ssh -G`, no connection).
  deployCa = import ./_deploy-ca.nix;
  useCa = keys.deployCa != null;
  useStaticKey = keys.nixbotDeploy != null;
  openbaoUrl = "https://${hellebore.loadBalancers.addresses.openbao.name}";
  pushClaim = name: "default.deploy-${name}";
  scheduleClaim = name: "deploy-${name}";
  deploySsh = pkgs.writeShellApplication {
    name = "ssh";
    runtimeInputs = with pkgs; [
      coreutils
      curl
      gnused
      jq
      util-linux
    ];
    text = ''
      sign() {
        local hdr="$DEPLOY_CERT_KEY.hdr" tok signed path
        if [ -n "''${DEPLOY_APPROVAL_TOKEN_FILE:-}" ]; then
          # An approval-only host (deployApproved below): the token grants
          # minted on approval, which may sign this one role and is kept
          # for the whole run (the effect revokes it at exit).
          [ -s "$DEPLOY_APPROVAL_TOKEN_FILE" ] || return 1
          (umask 077; printf 'X-Vault-Token: %s\n' "$(cat "$DEPLOY_APPROVAL_TOKEN_FILE")" >"$hdr")
          path="$DEPLOY_SIGN_PATH"
        else
          JWT="$(NIXBOT_ID_TOKEN_REQUEST_URL=${nixbotLocal}/api/v1/id-token \
            nixbot-id-token ${deployCa.audience})" || return 1
          export JWT
          tok="$(jq -n '{role: "${deployCa.jwtRole}", jwt: env.JWT}' \
            | curl -fsS --max-time 20 --cacert ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt \
                -X POST --data @- ${openbaoUrl}/v1/auth/nixbot/login \
            | jq -er .auth.client_token)" || { unset JWT; return 1; }
          unset JWT
          (umask 077; printf 'X-Vault-Token: %s\n' "$tok" >"$hdr")
          unset tok
          path=${deployCa.mount}/sign/${deployCa.sshRole}
        fi
        signed="$(jq -n --rawfile k "$DEPLOY_CERT_KEY.pub" --arg p "$DEPLOY_PRINCIPALS" \
            '{public_key: $k, valid_principals: $p, cert_type: "user"}' \
          | curl -fsS --max-time 20 --cacert ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt \
              -H @"$hdr" -X POST --data @- "${openbaoUrl}/v1/$path" \
          | jq -er .data.signed_key)" || { rm -f "$hdr"; return 1; }
        if [ -z "''${DEPLOY_APPROVAL_TOKEN_FILE:-}" ]; then
          curl -fsS --max-time 10 --cacert ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt \
            -H @"$hdr" -X POST ${openbaoUrl}/v1/auth/token/revoke-self >/dev/null || true
        fi
        rm -f "$hdr"
        printf '%s\n' "$signed" >"$DEPLOY_CERT_KEY-cert.pub.new"
        mv "$DEPLOY_CERT_KEY-cert.pub.new" "$DEPLOY_CERT_KEY-cert.pub"
      }
      # Seconds since a file changed; a missing one is ancient.
      age() { echo $(($(date +%s) - $(stat -c %Y "$1" 2>/dev/null || echo 0))); }

      if [ -n "''${DEPLOY_CERT_KEY:-}" ]; then
        exec 7>>"$DEPLOY_CERT_KEY.lock"
        flock 7
        if [ "$(age "$DEPLOY_CERT_KEY-cert.pub")" -lt 240 ]; then
          :
        elif [ -n "''${DEPLOY_STATIC_KEY:-}" ] && [ "$(age "$DEPLOY_CERT_KEY.failed")" -lt 240 ]; then
          : # failed moments ago: the static key, without asking again yet
        else
          if sign; then
            rm -f "$DEPLOY_CERT_KEY.failed"
            echo "deploy-ssh: certificate for $DEPLOY_PRINCIPALS, $(${pkgs.openssh}/bin/ssh-keygen -Lf "$DEPLOY_CERT_KEY-cert.pub" | sed -n 's/^ *Valid: //p')" >&2
          else
            touch "$DEPLOY_CERT_KEY.failed"
            if [ -n "''${DEPLOY_STATIC_KEY:-}" ]; then
              echo "deploy-ssh: no certificate from OpenBao; using the static deploy key" >&2
            else
              echo "deploy-ssh: no certificate from OpenBao (${openbaoUrl}); can't log in" >&2
              exit 255
            fi
          fi
        fi
        exec 7>&-
      fi
      exec ${pkgs.openssh}/bin/ssh "$@"
    '';
  };

  # What every deploy effect is given: attic's push token, the static key
  # while there is one, and ID tokens for OpenBao once the CA is in use.
  deploySecrets = {
    attic = "attic";
  }
  // lib.optionalAttrs useStaticKey { deploy = "deploy"; };
  deployAudiences = lib.optional useCa deployCa.audience;

  deployInputs =
    lib.optional useCa deploySsh
    ++ (with pkgs; [
      attic-client
      coreutils
      curl
      findutils
      gnugrep
      gnused
      jq
      nix
      openssh
      util-linux
    ]);

  # The deploys' lock: flock(1) on one file, bound read-only into every
  # effect's sandbox (../hosts/nixbot/nixbot.nix, effects.extraSandboxPaths),
  # held until the script exits. A manual run (onSchedule, "Run now") takes
  # no part in nixbot's lock queues, so this is what orders it against a
  # push's deploys. Two modes, as a reader-writer lock:
  #   exclusive  alone: the cluster's nodes (a node's deploy may
  #              live-migrate nixbot's VM, which cuts every connection the
  #              VM has open: build 23 lost the cloud VMs' ssh sessions
  #              mid-switch that way, 4 s after nixbot moved), and the
  #              deploys of greennet (manual) and the Arista (approved),
  #              which the other deploys' paths go through (the Pis'
  #              deploy-jump, the cloud VMs' NAT).
  #   shared     side by side: everything else (dandelion0, the cloud VMs,
  #              vm-canary, the Pis). One at a time, #63's round took an
  #              hour, most of it the Pis' 12-19 minutes each (2026-12-10).
  # flock(1) doesn't queue fairly: a node waits until no shared deploy is
  # left, which in one round is a few. Up to an hour, then it gives up.
  deployLockFile = "/run/nixbot-deploy/lock";
  # Without the file (nixbot not yet switched to a system that makes it and
  # binds it in), deploys go ahead unlocked rather than all failing.
  holdDeployLock = mode: holdDeployLockWithin mode 3600;
  # A shorter wait for the switch deploys, which take the lock after an
  # approval whose token lives 30 minutes.
  holdDeployLockWithin =
    mode: secs:
    let
      flag =
        {
          shared = "-s";
          exclusive = "-x";
        }
        .${mode};
    in
    ''
      if [ -e ${deployLockFile} ]; then
        exec 8<${deployLockFile}
        if ! flock ${flag} -n 8; then
          echo "--- waiting for the deploy lock (${mode})"
          flock ${flag} -w ${toString secs} 8 || { echo "still busy after ${toString secs}s; giving up"; exit 1; }
        fi
      else
        echo "--- no ${deployLockFile} in the sandbox (nixbot not switched yet?): not locking"
      fi
    '';

  # Shell: the identities (the certificate's key in $certKey, see deploySsh
  # above, and/or the static key in $key), NIX_SSHOPTS for the host (with
  # the hop through deploy-jump for the Pis), and `remote <command>` for the
  # forced command there (../aspects/deploy-target.nix). `claim` is the
  # effect's name as nixbot's ID tokens carry it (pushClaim, scheduleClaim),
  # the principal the host accepts; deploy-jump is added where the path
  # needs it. ssh loads $certKey-cert.pub beside $certKey by itself and
  # offers it first.
  sshSetup =
    {
      name,
      claim,
      principals ? [ claim ] ++ lib.optional (viaJump name) deployCa.jumpPrincipal,
    }:
    let
      jump = viaJump name;
      knownHosts = pkgs.writeText "known_hosts-${name}" (
        "${name} ${keys.hostKeys.${name}}\n"
        + lib.optionalString jump "greennet ${keys.hostKeys.greennet}\n"
      );
      identities = lib.concatStringsSep " " (
        lib.optional useCa "-i $certKey" ++ lib.optional useStaticKey "-i $key"
      );
      sshOpts = "${identities} -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=${knownHosts} -o ConnectTimeout=20 -o ServerAliveInterval=15";
      # Line by line, so that without the CA the script is what it was.
      identitySetup =
        lib.optionalString useStaticKey ''
          (umask 077; readSecretString deploy .privateKey >"$key")
        ''
        + lib.optionalString (useStaticKey && useCa) ''
          export DEPLOY_STATIC_KEY="$key"
        ''
        + lib.optionalString useCa ''
          certKey="$TMPDIR/deploy-cert-key"
          [ -e "$certKey" ] || ssh-keygen -q -t ed25519 -N "" -C ${lib.escapeShellArg claim} -f "$certKey"
          export DEPLOY_CERT_KEY="$certKey" DEPLOY_PRINCIPALS=${lib.escapeShellArg (lib.concatStringsSep "," principals)}
        '';
    in
    ''
      key="$TMPDIR/deploy-key"
      ${identitySetup}export NIX_SSHOPTS="${sshOpts} -o HostKeyAlias=${name}"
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
      ${lib.optionalString useCa ''
        # The certificate now, where its outcome is in the log (see deploySsh).
        # shellcheck disable=SC2086
        ssh $NIX_SSHOPTS -T -G "$dest" >/dev/null
      ''}
    '';

  # Shell for every deploy: push the system to attic, then copy the closure
  # to the host as `deploy` (sshSetup above).
  copySystem = copySystemAs null;
  # principals: null for the default (the effect's name, plus deploy-jump on
  # the Pis' path), or the approval-only principal (deployApproved).
  copySystemAs =
    principals: name: claim: toplevel:
    let
      # Nothing from cache.nixos.org on the host itself for the Pis: no
      # internet on shamrock-power, so asking would only wait out timeouts.
      # Those paths go through nixbot instead, signatures and all.
      substitute = lib.optionalString (!viaJump name) "--substitute-on-destination";
    in
    ''
      ${atticPush hellebore toplevel}
      export NIX_CONFIG="experimental-features = nix-command"
      ${sshSetup (
        { inherit name claim; } // lib.optionalAttrs (principals != null) { inherit principals; }
      )}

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

  # nixbot's own lock, one per host: a host's deploys go out one at a time
  # and in build order, so two pushes in quick succession can't switch a
  # host to the older system last. Deploys of different hosts don't wait
  # on each other here; the file lock above decides what runs side by side.
  # Evaluations are bounded on their own (NIXBOT_EFFECTS_EVAL_JOBS,
  # ../hosts/nixbot/): unbounded, seven deploys once instantiated at once
  # (~2 GiB each) and hit nixbot.service's MemoryMax.
  # The render keeps its own lock ("manifests"), so a node's migration of
  # nixbot can still cut one short; it runs first with no dependencies and
  # takes seconds, and a failed push is simply run again.
  deployLock = name: "deploy-${name}";

  # Every host but the cluster's nodes: copy, switch.
  deploy =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
    in
    mkEffect {
      name = "deploy-${name}";
      lock = deployLock name;
      when.changed.system = "${toplevel}";
      secretsMap = deploySecrets;
      idTokenAudiences = deployAudiences;
      inputs = deployInputs;
      effectScript = ''
        ${holdDeployLock "shared"}
        ${copySystem name (pushClaim name) toplevel}
        remote switch ${toplevel}
        rm -f "$key"
      '';
    };

  # The cluster's nodes, one at a time (decided with the operator,
  # 2026-12-07). In node order, each `after` the one before, and each with
  # the deploy lock exclusive (nothing else deploys while a node switches):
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
    mkEffect {
      name = "deploy-${name}";
      lock = deployLock name;
      after = lib.optional (previous != null) [
        "default"
        "deploy-${previous}"
      ];
      when.changed.system = "${toplevel}";
      secretsMap = deploySecrets;
      idTokenAudiences = deployAudiences;
      inputs = deployInputs ++ [ pkgs.kubectl ];
      effectScript = ''
        ${holdDeployLock "exclusive"}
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

        ${copySystem name (pushClaim name) toplevel}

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
  # Used by greennet's manual deploy and the Pis' deploys on merge.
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
      lock = deployLock name;
      when.changed.system = "${toplevel}";
      secretsMap = deploySecrets;
      idTokenAudiences = deployAudiences;
      inputs = deployInputs;
      effectScript = ''
        ${holdDeployLock "shared"}
        say() { printf '%s\n' "${name}: $1" "''${@:2}"; }
        system=${toplevel}

        ${copySystem name (pushClaim name) toplevel}
        ${safeSwitch name}
      '';
    };

  # nixbot, which runs these effects, can't switch itself from one: the
  # switch restarts nixbot.service (whenever nixbot, its config or one of
  # its secrets changes), which kills this effect and fails every other
  # effect then running, for good (nixbot resumes interrupted builds, never
  # effects). The plan had it manual, `just k8s vm-switch nixbot` (which
  # does the same damage if effects are running: build 34's chain,
  # 2026-12-07). So the effect only copies the system and hands it to the
  # host (`schedule`, ../aspects/deploy-target.nix selfSwitch), whose own
  # detached unit waits until no build or effect is pending or running,
  # then makes the safe switch there with nixbot's health checks
  # (../hosts/nixbot/nixbot.nix). The effect succeeds once it is scheduled;
  # it prints the previous self-switch's outcome, so a failure shows up in
  # the next run's log (and `journalctl -u shamrock-self-switch`, agent-ro).
  # Over the loopback, as deploy@127.0.0.1 with the effect's certificate.
  # The deploy lock shared: the copy is a few seconds (nixbot built the
  # system, so its closure is already in its store).
  deploySelf =
    name: c:
    let
      toplevel = c.config.system.build.toplevel;
    in
    mkEffect {
      name = "deploy-${name}";
      lock = deployLock name;
      when.changed.system = "${toplevel}";
      secretsMap = deploySecrets;
      idTokenAudiences = deployAudiences;
      inputs = deployInputs;
      effectScript = ''
        ${holdDeployLock "shared"}
        ${copySystem name (pushClaim name) toplevel}
        remote schedule ${toplevel}
        rm -f "$key"
      '';
    };

  # --- Approval-only hosts ------------------------------------------------
  # greennet (approvedHosts above): on a push to main that changes its
  # system, and on "Run now" (schedule `manual`, which nixbot runs only for
  # a repository admin: `nbo schedule run manual deploy-<name> -f` works
  # too), always after the operator approves the run in grants
  # (`host-deploy/<host>`). "Run now" alone until 2026-12-16; `/deploy
  # <name>` PR comments before 2026-12-09.
  #
  # The approval is what CI logs in with: the host's deploy user accepts
  # only `<host>-approved` (../aspects/deploy-target.nix `principals`), and
  # only the token grants mints on approval (approved-host-<host>, an hour,
  # 30 uses) may get that signed. The certificate wrapper (deploySsh) signs
  # with that token while DEPLOY_APPROVAL_TOKEN_FILE is set, re-signing every
  # 4 minutes as usual, and the token is revoked when the run ends.
  #
  # Before approval nothing touches the host: the request shows the closure
  # diff against main's previous build with another tree (switch-ci base,
  # best effort; the deploy plan on the PR has the same). After it: the
  # exclusive lock (never beside any other deploy; waited for 30 minutes at
  # most, inside the token's hour), then the copy and the safe switch
  # (safeSwitch above, with the checks on the host itself,
  # ../hosts/greennet/deploy.nix). The outcome is in the run's log.
  deployApproved =
    name: c:
    {
      claim,
      rev ? "",
      withChanged ? true,
    }:
    let
      toplevel = c.config.system.build.toplevel;
      principal = deployCa.approvedPrincipal name;
      note = pkgs.writeText "${name}-approval-note" ''
        Deploys this commit's NixOS system to ${name} with the safe switch: `try`
        (profile and bootloader untouched, a 10-minute dead-man timer on the host),
        then the host's own health checks twice over fresh connections, then
        `confirm`; unhealthy means an immediate rollback, unreachable means the
        timer rolls back. Approval signs the deploy's certificates for an hour.
      '';
    in
    mkEffect (
      {
        name = "deploy-${name}";
        lock = deployLock name;
        secretsMap = deploySecrets // {
          nixbot-api = "nixbot-api";
        };
        idTokenAudiences = deployAudiences ++ [ "grants" ];
        inputs = deployInputs ++ [ packages.switch-ci ];
        effectScript = ''
          export NIXBOT_API_URL=${nixbotLocal}
          export NIXBOT_ID_TOKEN_REQUEST_URL=${nixbotLocal}/api/v1/id-token
          rev=${lib.escapeShellArg rev}
          tok="$TMPDIR/approval-token"
          trap 'switch-ci revoke --openbao-url ${openbaoUrl} --token-file "$tok" || true' EXIT
          say() { printf '%s\n' "--- ${name}: $1" "''${@:2}"; }
          system=${toplevel}

          # The closure diff against main's previous build, for the request.
          details="$TMPDIR/details"
          printf 'Target system: %s\n\n' "$system" >"$details"
          summary="${name}: deploy $(basename "$system") (no base to diff against)"
          if token="$(readSecretString nixbot-api .token 2>/dev/null)"; then
            base="$(NIXBOT_REPO_API_TOKEN="$token" switch-ci base --repo-api ${repoApi} --attr host-${name})"
            unset token
            prev="$(jq -r '.path // empty' <<<"$base")"
            if [ -n "$prev" ]; then
              label="$(jq -r .label <<<"$base")"
              nix --extra-experimental-features nix-command store diff-closures "$prev" "$system" >"$TMPDIR/closure" || true
              n="$(grep -c . "$TMPDIR/closure" || true)"
              # diff-closures lists version and size changes only, so a
              # config-only change (a line in /etc) shows as none: run 3008
              # said "0 closure change(s)" for a new deploy key line.
              if [ "$prev" = "$system" ]; then
                summary="${name}: system unchanged since $label; re-deploy"
              elif [ "$n" = 0 ]; then
                summary="${name}: configuration changed since $label (no package changes)"
                echo "(no package version or size changes: configuration only)" >"$TMPDIR/closure"
              else
                summary="${name}: $n package change(s) since $label"
              fi
              { echo "--- closure, $label -> this commit ---"; cat "$TMPDIR/closure"; } >>"$details"
              echo "--- closure, $label -> this commit"
              cat "$TMPDIR/closure"
            fi
          fi

          echo "--- approval"
          switch-ci request \
            --kind host-deploy \
            --target ${name} \
            --summary "$summary" \
            --details-file "$details" \
            --note-file ${note} \
            --grants-url ${grantsUrl} \
            --commit "$rev" \
            --token-out "$tok"

          ${holdDeployLockWithin "exclusive" 1800}

          export DEPLOY_APPROVAL_TOKEN_FILE="$tok" DEPLOY_SIGN_PATH=${deployCa.mount}/sign/${principal}
          ${copySystemAs [ principal ] name claim toplevel}
          ${safeSwitch name}
        '';
      }
      // lib.optionalAttrs withChanged {
        when.changed.system = "${toplevel}";
      }
    );

  # --- Switches, on merge with approval ------------------------------------
  # Phase 5 of ~/plans/iac-deploys.md (the Easy Smart) and its Arista
  # follow-up. On a push to main that changes a switch's generated config,
  # and on "Run now" (schedule `manual`): ask grants for a
  # `switch-deploy/<switch>` approval, then converge the switch with the same
  # tool as its just recipe. Neither switch's credential exists in CI before
  # approval (./switch-ci.nix), so the request shows the generated config's
  # change since main's previous build with another tree (`switch-ci base`,
  # with the nixbot-api token; best effort) and the whole target config;
  # the live diff is in the run's log. The deploy lock is taken only after
  # approval: held through the wait (up to an hour) it would hold off every
  # node deploy. Inert until keys.deployCa is set.
  grantsUrl = "http://grants.grants.svc.${hellebore.domain}:8081";
  switchApproval =
    {
      target,
      attr,
      name,
      host,
      note,
    }:
    ''
      export NIXBOT_API_URL=${nixbotLocal}
      export NIXBOT_ID_TOKEN_REQUEST_URL=${nixbotLocal}/api/v1/id-token
      config=${packages.${attr}}
      prev="" prevLabel="main's previous build"
      if token="$(readSecretString nixbot-api .token 2>/dev/null)"; then
        base="$(NIXBOT_REPO_API_TOKEN="$token" switch-ci base --repo-api ${repoApi} --attr ${attr})"
        unset token
        prev="$(jq -r '.path // empty' <<<"$base")"
        [ -z "$prev" ] || prevLabel="$(jq -r .label <<<"$base")"
      fi
      if [ -n "$prev" ]; then
        echo "--- generated config, $prevLabel -> this commit"
        diff -u "$prev" "$config" || true
      fi

      echo "--- approval"
      switch-ci request \
        --target ${target} \
        --config "$config" \
        --config-name ${attr} \
        --previous-config "$prev" \
        --previous-label "$prevLabel" \
        --switch-name ${name} \
        --switch-host ${host} \
        --note-file ${pkgs.writeText "${target}-approval-note" note} \
        --grants-url ${grantsUrl} \
        --commit "$rev" \
        --token-out "$tok"
    '';
  switchEffect =
    {
      target,
      attr,
      rev,
      withChanged,
      inputs,
      effectScript,
    }:
    mkEffect (
      {
        name = "deploy-${target}";
        lock = target;
        secretsMap = lib.optionalAttrs useStaticKey { deploy = "deploy"; } // {
          nixbot-api = "nixbot-api";
        };
        idTokenAudiences = deployAudiences ++ [ "grants" ];
        inputs =
          deployInputs
          ++ [
            packages.switch-ci
            pkgs.diffutils
          ]
          ++ inputs;
        effectScript = ''
          rev=${lib.escapeShellArg rev}
          tok="$TMPDIR/approval-token"
          ${effectScript}
        '';
      }
      // lib.optionalAttrs withChanged {
        when.changed.config = "${packages.${attr}}";
      }
    );

  # The Easy Smart (TL-SG1024DE): the approval token reads the web UI's one
  # password (kv/switches/easysmart) at once and is revoked, since the lock
  # wait can outlast it. Then deploy-jump forwards this effect's own
  # certificate principal to the switch's :80 and nowhere else
  # (../aspects/services/wg-deploy.nix); shared lock, so never beside
  # greennet's or the Arista's manual deploys, which carry its path. No
  # --cut-uplink: the engine refuses to move the uplink's native VLAN, and
  # the run fails; that cutover is done by hand.
  easysmartSwitch = ipam.switches.easysmart;
  deployEasysmart =
    {
      claim,
      rev ? "",
      withChanged ? true,
    }:
    switchEffect {
      target = "easysmart";
      attr = "easysmart-config";
      inherit rev withChanged;
      inputs = [ ];
      effectScript = ''
        pw="$TMPDIR/easysmart-password"
        sock="$TMPDIR/easysmart-ssh.sock"
        cleanup() {
          [ -S "$sock" ] && ssh -S "$sock" -O exit forward 2>/dev/null
          switch-ci revoke --openbao-url ${openbaoUrl} --token-file "$tok" || true
          rm -f "$pw"
        }
        trap cleanup EXIT

        ${switchApproval {
          target = "easysmart";
          attr = "easysmart-config";
          name = easysmartSwitch.hostname;
          host = easysmartSwitch.mgmtIpv4;
          note = ''
            The switch has a single admin account, released by this approval, so its live
            state is read only afterwards: the effect log shows the live diff, apply re-reads
            and fails on anything that did not take, and a change of the uplink's native
            VLAN (--cut-uplink) is refused from CI. The management IP is never written.
          '';
        }}
        switch-ci kv-read --openbao-url ${openbaoUrl} --token-file "$tok" \
          --path switches/easysmart --field admin-password --out "$pw"

        ${holdDeployLock "shared"}

        # deploy-jump with this effect's own principal only: the line that
        # forwards to the switch's web UI (wg-deploy.nix).
        ${sshSetup {
          name = "greennet";
          inherit claim;
          principals = [ claim ];
        }}
        port="$(shuf -i 20000-60000 -n 1)"
        echo "--- forward 127.0.0.1:$port -> ${easysmartSwitch.mgmtIpv4}:80 via deploy-jump"
        # shellcheck disable=SC2086
        ssh $NIX_SSHOPTS -o ExitOnForwardFailure=yes -f -N -M -S "$sock" \
          -L "127.0.0.1:$port:${easysmartSwitch.mgmtIpv4}:80" \
          deploy-jump@${ipam.deployOverlay.greennet}

        echo "--- easysmart apply"
        switch-ci easysmart-apply \
          --engine ${packages.easysmart-engine}/bin/easysmart-engine \
          --url "http://127.0.0.1:$port" \
          --password-file "$pw" \
          --switch-name ${easysmartSwitch.hostname}
      '';
    };

  # The Arista: the same tool as `just arista apply`
  # (../network/arista/_deploy.nix), which commits with the switch's
  # 5-minute auto-revert timer and confirms only once BGP is up and
  # greennet has every shamrock prefix. The path:
  #   nixbot --wg-deploy--> deploy-jump@greennet -W 10.61.0.2:22 (out of band)
  #     --> nixbot@arista with a 10-minute certificate for `arista-approved`
  # and greennet's view of the result through its own `health` over the
  # deploy user. The certificate is signed after the lock, with the
  # approval token (approved-switch-arista: it may only sign that principal,
  # ./deploy-ca.nix), which is then revoked; the token lives 30 minutes, so
  # the exclusive lock (never beside a node, greennet or Easy Smart deploy)
  # is waited for 20 at most. A run that times out there is rerun from
  # nixbot ("Run now") and approved again. The run's log has the session's
  # diff and the checks; #nixbot gets the outcome.
  aristaSwitch = ipam.switches.arista;
  deployArista =
    {
      claim,
      rev ? "",
      withChanged ? true,
    }:
    switchEffect {
      target = "arista";
      attr = "arista-startup-config";
      inherit rev withChanged;
      inputs = [ packages.arista-deploy ];
      effectScript = ''
        aristaKey="$TMPDIR/arista-key"
        cleanup() {
          switch-ci revoke --openbao-url ${openbaoUrl} --token-file "$tok" || true
          rm -f "$aristaKey" "$aristaKey.pub" "$aristaKey-cert.pub"
        }
        trap cleanup EXIT

        ${switchApproval {
          target = "arista";
          attr = "arista-startup-config";
          name = aristaSwitch.hostname;
          host = aristaSwitch.oobIpv4;
          note = ''
            Applied in an EOS config session from `rollback clean-config` (anything not in
            the file is removed), committed with a ${aristaSwitch.commitTimer} auto-revert timer, and confirmed
            only once both BGP sessions are up and greennet's health checks pass (every
            shamrock prefix learned); otherwise the switch reverts by itself. The live
            session diff is in the effect log. Approval signs one 10-minute certificate.
          '';
        }}

        ${holdDeployLockWithin "exclusive" 1200}

        # greennet's deploy user (its health checks) and deploy-jump (the
        # out-of-band path), with this effect's deploy certificate.
        ${sshSetup {
          name = "greennet";
          inherit claim;
          principals = [
            claim
            deployCa.jumpPrincipal
          ];
        }}
        cat >"$TMPDIR/greennet-health" <<EOF
        #!${pkgs.runtimeShell}
        exec ssh $NIX_SSHOPTS deploy@${ipam.deployOverlay.greennet} health
        EOF
        chmod +x "$TMPDIR/greennet-health"
        cat >"$TMPDIR/ssh_config-arista" <<EOF
        Host ${aristaSwitch.oobIpv4}
          ProxyCommand ssh $NIX_SSHOPTS -W %h:%p deploy-jump@${ipam.deployOverlay.greennet}
        EOF

        ssh-keygen -q -t ed25519 -N "" -C ${lib.escapeShellArg claim} -f "$aristaKey"
        switch-ci ssh-sign --openbao-url ${openbaoUrl} --token-file "$tok" \
          --sign-path ${deployCa.mount}/sign/${deployCa.aristaRole} \
          --principal ${deployCa.aristaPrincipal} \
          --public-key "$aristaKey.pub" --out "$aristaKey-cert.pub"
        export ARISTA_USER=nixbot ARISTA_KEY="$aristaKey" ARISTA_JUMP="" \
          ARISTA_SSH_CONFIG="$TMPDIR/ssh_config-arista" \
          ARISTA_GREENNET_HEALTH="$TMPDIR/greennet-health"

        echo "--- arista-deploy apply ($(basename "$config"))"
        set +e
        arista-deploy apply 2>&1 | tee "$TMPDIR/arista.log"
        rc="''${PIPESTATUS[0]}"
        set -e
        if [ "$rc" = 0 ]; then
          echo "--- applied and confirmed (saved to startup-config)" | tee -a "$TMPDIR/arista.log"
        else
          echo "--- NOT confirmed: a commit that went in reverts by itself when the switch's ${aristaSwitch.commitTimer} timer runs out; \`just arista abort\` reverts now" | tee -a "$TMPDIR/arista.log"
        fi
        switch-ci notify --switch-name ${aristaSwitch.hostname} --effect deploy-arista --rc "$rc" <"$TMPDIR/arista.log"
        exit "$rc"
      '';
    };

  # --- Deploy plan ---------------------------------------------------------
  # P5 step 4: on every pull request that builds green, a comment saying
  # what merging it would deploy (../ci/deploy-plan.nix renders it), edited
  # in place on each new push. An event effect: always evaluated from main,
  # whatever the PR changes, and it runs nothing from the PR. It reads both
  # sides' output paths from nixbot's own API (the PR's green build and
  # main's newest green one from before it), so it evaluates nothing itself;
  # a fresh evaluation of every host would take ~6 GiB twice.
  #
  # "Before it": the base is main's newest green build numbered below the
  # PR's build, i.e. main as the PR found it, not main's newest. The effect
  # can run after the merge (it waits for the build, then in the queue), and
  # by then main's newest build may be this very PR's: nixbot reuses a
  # build for an identical tree, so main's push of the merge was build 64,
  # the PR's own, and PR #60's plan compared build 64 with itself and said
  # no host changed while every deploy target was switching (2026-12-10).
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
        else if viaJump name || lib.elem name safeHosts then
          "safe"
        else if lib.elem name selfHosts then
          "self"
        else if lib.elem name approvedHosts then
          "approval in grants"
        else
          "ci"
      ) deployable
    )
  );
  s3Address = hellebore.loadBalancers.addresses.s3;
  deployPlan = mkEffect {
    name = "deploy-plan";
    when.branches = [ "main" ];
    secretsMap.nixbot-api = "nixbot-api";
    idTokenAudiences = [ deployCa.audience ];
    inputs = [
      packages.deploy-plan
      packages.tofu-pr-plan
      packages.tofu-cloudflare.tofu
      packages.tofu-openbao.tofu
      pkgs.coreutils
      pkgs.curl
      pkgs.gnused
      pkgs.jq
      pkgs.nix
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

      bao_login() {
        local role="$1" hdr="$2" tok
        JWT="$(NIXBOT_ID_TOKEN_REQUEST_URL=${nixbotLocal}/api/v1/id-token \
          nixbot-id-token ${deployCa.audience})" || return 1
        export JWT
        tok="$(jq -n --arg role "$role" '{role: $role, jwt: env.JWT}' \
          | curl -fsS --max-time 20 --cacert ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt \
              -X POST --data @- ${openbaoUrl}/v1/auth/nixbot/login \
          | jq -er .auth.client_token)" || { unset JWT; return 1; }
        unset JWT
        (umask 077; printf 'X-Vault-Token: %s\n' "$tok" >"$hdr")
        unset tok
      }
      bao_revoke() {
        local hdr="$1"
        [ -e "$hdr" ] || return 0
        curl -fsS --max-time 10 --cacert ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt \
          -H @"$hdr" -X POST ${openbaoUrl}/v1/auth/token/revoke-self >/dev/null || true
        rm -f "$hdr"
      }
      bao_kv() {
        local hdr="$1" path="$2"
        curl -fsS --max-time 20 --cacert ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt \
          -H @"$hdr" "${openbaoUrl}/v1/kv/data/$path"
      }

      prBuild="$(jq -r .build.number "$NIXBOT_EVENT_JSON")"
      prRev="$(jq -r .build.rev "$NIXBOT_EVENT_JSON")"
      main=null
      for page in 1 2 3 4 5; do
        resp="$(api "/builds?branch=main&status=succeeded&page=$page")"
        main="$(jq -c --argjson pb "$prBuild" \
          '[.items[] | select(.pr_number == null and .number < $pb)][0]' <<<"$resp")"
        [ "$main" != null ] && break
        [ "$(jq -r .has_next <<<"$resp")" = true ] || break
      done
      [ "$main" != null ] || { echo "no green main build older than build $prBuild" >&2; exit 1; }
      mainBuild="$(jq -r .number <<<"$main")"
      mainRev="$(jq -r .commit_sha <<<"$main")"
      outputs "$mainBuild" >"$TMPDIR/base.json"
      outputs "$prBuild" >"$TMPDIR/head.json"
      echo "main: build $mainBuild ($mainRev), $(jq length "$TMPDIR/base.json") outputs"
      echo "PR #$NIXBOT_PR_NUMBER: build $prBuild ($prRev), $(jq length "$TMPDIR/head.json") outputs"
      unset token

      cf_old="$(jq -r '."tofu-cloudflare" // empty' "$TMPDIR/base.json")"
      cf_new="$(jq -r '."tofu-cloudflare" // empty' "$TMPDIR/head.json")"
      ob_old="$(jq -r '."tofu-openbao" // empty' "$TMPDIR/base.json")"
      ob_new="$(jq -r '."tofu-openbao" // empty' "$TMPDIR/head.json")"
      cf_changed=0
      ob_changed=0
      if [ "$cf_old" != "$cf_new" ] && [ -n "$cf_new" ]; then cf_changed=1; fi
      if [ "$ob_old" != "$ob_new" ] && [ -n "$ob_new" ]; then ob_changed=1; fi

      tofu_dir="$TMPDIR/tofu"
      mkdir -p "$tofu_dir"
      plan_failed=0

      if [ "$cf_changed" = 1 ] || [ "$ob_changed" = 1 ]; then
        secrets_hdr="$TMPDIR/bao-secrets.hdr"
        bao_ok=0
        if bao_login deploy-plan-secrets "$secrets_hdr"; then
          if state_ro_json="$(bao_kv "$secrets_hdr" tofu/state-ro)" \
             && state_pp_json="$(bao_kv "$secrets_hdr" tofu/state-passphrase)"; then
            AWS_ACCESS_KEY_ID="$(jq -er '.data.data["access-key-id"]' <<<"$state_ro_json")"
            AWS_SECRET_ACCESS_KEY="$(jq -er '.data.data["secret-access-key"]' <<<"$state_ro_json")"
            TOFU_STATE_PASSPHRASE="$(jq -er '.data.data.passphrase' <<<"$state_pp_json")"
            export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY TOFU_STATE_PASSPHRASE
            unset state_ro_json state_pp_json
            bao_ok=1
          fi
          if [ "$cf_changed" = 1 ] && [ "$bao_ok" = 1 ]; then
            if cf_json="$(bao_kv "$secrets_hdr" tofu/cloudflare-ro)"; then
              CLOUDFLARE_API_TOKEN="$(jq -er '.data.data["api-token"]' <<<"$cf_json")"
              export CLOUDFLARE_API_TOKEN
              unset cf_json
            else
              echo "missing kv/tofu/cloudflare-ro in OpenBao" >"$tofu_dir/cloudflare.err"
              plan_failed=1
              cf_changed=0
            fi
          fi
          bao_revoke "$secrets_hdr"
        else
          echo "OpenBao login failed (deploy-plan-secrets)" >"$tofu_dir/secrets.err"
          if [ "$cf_changed" = 1 ]; then cp "$tofu_dir/secrets.err" "$tofu_dir/cloudflare.err"; fi
          if [ "$ob_changed" = 1 ]; then cp "$tofu_dir/secrets.err" "$tofu_dir/openbao.err"; fi
          plan_failed=1
          cf_changed=0
          ob_changed=0
        fi

        if [ "$bao_ok" = 0 ] && [ "$plan_failed" = 0 ]; then
          echo "missing state credentials in OpenBao (run just tofu ci-setup)" >"$tofu_dir/secrets.err"
          if [ "$cf_changed" = 1 ]; then cp "$tofu_dir/secrets.err" "$tofu_dir/cloudflare.err"; fi
          if [ "$ob_changed" = 1 ]; then cp "$tofu_dir/secrets.err" "$tofu_dir/openbao.err"; fi
          plan_failed=1
          cf_changed=0
          ob_changed=0
        fi

        if [ "$cf_changed" = 1 ]; then
          if nix-store --realise "$cf_new" >/dev/null 2>&1; then
            if ! tofu-pr-plan \
              --stack cloudflare \
              --pr-config "$cf_new" \
              --main-config ${packages.tofu-cloudflare.config} \
              --backend ${packages.tofu-cloudflare.backend} \
              --tofu ${packages.tofu-cloudflare.tofu}/bin/tofu \
              --allowed-prefix cloudflare_ \
              --s3-host ${s3Address.name} \
              --s3-ipv4 ${s3Address.ipv4} \
              --encryption-template ${packages.tofu-cloudflare.encryptionTemplate} \
              --summary-out "$tofu_dir/cloudflare.summary.md" \
              --details-out "$tofu_dir/cloudflare.details.md" \
              2>"$TMPDIR/cf.stderr"; then
              cat "$TMPDIR/cf.stderr" >&2
              if [ -s "$TMPDIR/cf.stderr" ]; then
                head -n 1 "$TMPDIR/cf.stderr" >"$tofu_dir/cloudflare.err"
              else
                echo "tofu plan failed" >"$tofu_dir/cloudflare.err"
              fi
              plan_failed=1
            fi
          else
            echo "could not realise PR tofu-cloudflare output" >"$tofu_dir/cloudflare.err"
            plan_failed=1
          fi
          unset CLOUDFLARE_API_TOKEN
        fi

        if [ "$ob_changed" = 1 ]; then
          ob_hdr="$TMPDIR/bao-openbao.hdr"
          if nix-store --realise "$ob_new" >/dev/null 2>&1; then
            if bao_login deploy-plan-openbao "$ob_hdr"; then
              VAULT_TOKEN="$(sed 's/^X-Vault-Token: //' "$ob_hdr")"
              export VAULT_TOKEN
              if ! tofu-pr-plan \
                --stack openbao \
                --pr-config "$ob_new" \
                --main-config ${packages.tofu-openbao.config} \
                --backend ${packages.tofu-openbao.backend} \
                --tofu ${packages.tofu-openbao.tofu}/bin/tofu \
                --allowed-prefix vault_ \
                --s3-host ${s3Address.name} \
                --s3-ipv4 ${s3Address.ipv4} \
                --encryption-template ${packages.tofu-openbao.encryptionTemplate} \
                --summary-out "$tofu_dir/openbao.summary.md" \
                --details-out "$tofu_dir/openbao.details.md" \
                2>"$TMPDIR/ob.stderr"; then
                cat "$TMPDIR/ob.stderr" >&2
                if [ -s "$TMPDIR/ob.stderr" ]; then
                  head -n 1 "$TMPDIR/ob.stderr" >"$tofu_dir/openbao.err"
                else
                  echo "tofu plan failed" >"$tofu_dir/openbao.err"
                fi
                plan_failed=1
              fi
              unset VAULT_TOKEN
              bao_revoke "$ob_hdr"
            else
              echo "OpenBao login failed (deploy-plan-openbao)" >"$tofu_dir/openbao.err"
              plan_failed=1
            fi
          else
            echo "could not realise PR tofu-openbao output" >"$tofu_dir/openbao.err"
            plan_failed=1
          fi
        fi

        unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY TOFU_STATE_PASSPHRASE
      fi

      export DEPLOY_PLAN_BASE="''${mainRev:0:7} (build $mainBuild)"
      export DEPLOY_PLAN_HEAD="''${prRev:0:7} (build $prBuild)"
      export DEPLOY_PLAN_TOFU_DIR="$tofu_dir"
      deploy-plan "$TMPDIR/base.json" "$TMPDIR/head.json" ${deployModes} >"$TMPDIR/plan.md"
      cat "$TMPDIR/plan.md"
      nixbot-pr-comment --replace-marker deploy-plan <"$TMPDIR/plan.md"
      exit "$plan_failed"
    '';
  };

  # --- Cloudflare OpenTofu apply ------------------------------------------
  # Phase 4 of ~/plans/iac-deploys.md: plan read-only, auto-apply creates/
  # updates of safe zone types (`cloudflare_dns_record`,
  # `cloudflare_zone_setting`), or gate anything else via grants.shamrock.systems.
  tofuApplyCloudflare =
    {
      rev ? "",
      withChanged ? true,
    }:
    mkEffect (
      {
        name = "tofu-apply-cloudflare";
        lock = "tofu-cloudflare";
        idTokenAudiences = [
          deployCa.audience
          "grants"
        ];
        inputs = [
          packages.tofu-apply
          packages.tofu-cloudflare.tofu
          pkgs.coreutils
        ];
        effectScript = ''
          export NIXBOT_API_URL=${nixbotLocal}
          export NIXBOT_ID_TOKEN_REQUEST_URL=${nixbotLocal}/api/v1/id-token
          exec tofu-apply \
            --stack cloudflare \
            --config ${packages.tofu-cloudflare.config} \
            --backend ${packages.tofu-cloudflare.backend} \
            --tofu ${packages.tofu-cloudflare.tofu}/bin/tofu \
            --s3-host ${s3Address.name} \
            --s3-ipv4 ${s3Address.ipv4} \
            --encryption-template ${packages.tofu-cloudflare.encryptionTemplate} \
            --safe-types cloudflare_dns_record,cloudflare_zone_setting \
            --openbao-url ${openbaoUrl} \
            --plan-role tofu-apply-cloudflare-plan \
            --auto-role tofu-apply-cloudflare-auto \
            --grants-url http://grants.grants.svc.${hellebore.domain}:8081 \
            --commit ${lib.escapeShellArg rev}
        '';
      }
      // lib.optionalAttrs withChanged {
        when.changed.config = "${packages.tofu-cloudflare.config}";
      }
    );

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
        // {
          tofu-apply-cloudflare = onMain (tofuApplyCloudflare {
            rev = primaryRepo.rev or "";
          });
        }
        // lib.optionalAttrs useCa {
          deploy-easysmart = onMain (deployEasysmart {
            claim = pushClaim "easysmart";
            rev = primaryRepo.rev or "";
          });
          deploy-arista = onMain (deployArista {
            claim = pushClaim "arista";
            rev = primaryRepo.rev or "";
          });
        }
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deploy name c))) (
          lib.filterAttrs (
            name: _: !lib.elem name (nodeNames ++ approvedHosts ++ safeHosts ++ selfHosts) && !viaJump name
          ) deployable
        )
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deploySafe name c))) (
          lib.filterAttrs (name: _: viaJump name || lib.elem name safeHosts) deployable
        )
        // lib.mapAttrs' (
          name: c:
          lib.nameValuePair "deploy-${name}" (
            onMain (
              deployApproved name c {
                claim = pushClaim name;
                rev = primaryRepo.rev or "";
              }
            )
          )
        ) (lib.filterAttrs (name: _: lib.elem name approvedHosts) deployable)
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deploySelf name c))) (
          lib.filterAttrs (name: _: lib.elem name selfHosts) deployable
        )
        // lib.mapAttrs' (name: c: lib.nameValuePair "deploy-${name}" (onMain (deployNode name c))) (
          lib.filterAttrs (name: _: lib.elem name nodeNames) deployable
        );

      onEvent.pull_request.deploy-plan = deployPlan;

      # Manual deploys: a schedule that never comes due (see above).
      onSchedule.manual = {
        when.hour = [ ];
        outputs.effects =
          lib.mapAttrs' (
            name: c:
            lib.nameValuePair "deploy-${name}" (
              deployApproved name c {
                claim = scheduleClaim name;
                rev = primaryRepo.rev or "";
                withChanged = false;
              }
            )
          ) (lib.filterAttrs (name: _: lib.elem name approvedHosts) deployable)
          // {
            tofu-apply-cloudflare = tofuApplyCloudflare {
              rev = primaryRepo.rev or "";
              withChanged = false;
            };
          }
          // lib.optionalAttrs useCa {
            deploy-easysmart = deployEasysmart {
              claim = scheduleClaim "easysmart";
              rev = primaryRepo.rev or "";
              withChanged = false;
            };
            deploy-arista = deployArista {
              claim = scheduleClaim "arista";
              rev = primaryRepo.rev or "";
              withChanged = false;
            };
          };
      };
    };
}
