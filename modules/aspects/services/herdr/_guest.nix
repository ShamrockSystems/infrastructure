# The herdr coding-agent VM's own configuration, whatever runs it: the
# agent user and its lingering herdr-core, the toolchain and coding agents,
# git and gh as the Shamrock Agents GitHub App, the wg-herdr overlay to
# greennet, fleet SSH aliases with pinned host keys, the Kubernetes API
# forward, and the home directory (./_home.nix, ./_agents.nix).
#
# The platform is someone else's job: ../../../hosts/herdr/herdr.nix runs it
# as a KubeVirt VM on hellebore (secrets, home disk, network policy) and
# sets the options below. Until 2026-12 a MicroVM on dandelion0 ran it
# instead; keeping this part platform-free made that move a platform swap.
#
# Contract with the platform:
#   - secrets are files directly in /run/secrets: llm-api-key,
#     ssh-agent-key (0400 shamrock), github-app-key (0400 shamrock),
#     wg-herdr-private-key and wg-herdr-preshared-key (readable by
#     systemd-network), kubeconfig-<cluster> (shamrock);
#   - /home/shamrock is persistent, and ~/work holds the checkouts;
#   - networking reaches the internet, greennet's transit address (DNS,
#     NTP, wg-herdr) and the LLM gateway, and nothing else private.
{
  inputs,
  ipam,
  keys,
  # KubeVirt VMs (den hosts with a `kubevirt` attr), reached by name
  # through `virtctl port-forward` with HostKeyAlias=<name>.
  kubevirtHosts ? [ ],
}:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.shamrock.herdr;
  wg = ipam.agentOverlay;
  wgPeer = wg.peers.herdr;
  internetHosts = ipam.networks.shamrock-internet.statics;
  nutNodes = ipam.networks.shamrock-power.peers ++ ipam.networks.shamrock-power.members;
  # Kubernetes clusters the agents get an admin kubeconfig for, created on
  # hawthorn with `just k8s agent-kubeconfig <cluster>`. Reached through an
  # ssh forward via greennet's agent-jump (agent-access.nix allows exactly
  # these targets).
  k8sClusters = builtins.attrValues ipam.kubernetes.clusters;
  # Every forward binds the same 127.0.0.1:6443 (the kubeconfigs are minted
  # with that server), so only one cluster can be kubectl's default: the
  # first by name, held open by the `k8s-api-forward` user unit.
  k8sDefaultCluster = builtins.head k8sClusters;
  # Current herdr-core and coding agents (OSC 7501 for herdr's status
  # sidebar) come from nixpkgs-unstable, whatever pkgs the platform passes.
  unstable = import inputs.nixpkgs-unstable {
    inherit (pkgs.stdenv.hostPlatform) system;
    config.allowUnfree = true;
  };
  home = "/home/${cfg.home.user}";

  # Managed SSH client aliases for the fleet, included from ~/.ssh/config.
  # Plain hostnames (`greennet`, `dandelion0`, `hellebore*`, `nut-*`) use
  # Tier 0 read-only `agent-ro`; `<host>-ops` aliases use Tier 2  # short-lived SSH CA certificates pushed by `just agent-grant <host> [ttl]`.
  jumpTargets = internetHosts ++ nutNodes;

  # The cloud VMs (ipam.cloud: name -> public address), reached directly
  # over the internet rather than through greennet.
  cloudHosts = lib.mapAttrsToList (hostname: ipAddress: { inherit hostname ipAddress; }) ipam.cloud;
  mkDirectConf = t: ''
    Host ${t.hostname}
      HostName ${t.ipAddress}
      User agent-ro
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host ${t.hostname}-ops
      HostName ${t.ipAddress}
      User shamrock
      IdentityFile /run/secrets/ssh-agent-key
      CertificateFile ~/.ssh/certs/${t.hostname}-cert.pub
      IdentitiesOnly yes
      StrictHostKeyChecking yes
  '';

  mkJumpTargetConf = t: ''
    Host ${t.hostname}
      HostName ${t.ipAddress}
      User agent-ro
      ProxyJump agent-jump-greennet
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host ${t.hostname}-ops
      HostName ${t.ipAddress}
      User shamrock
      ProxyJump agent-jump-greennet
      IdentityFile /run/secrets/ssh-agent-key
      CertificateFile ~/.ssh/certs/${t.hostname}-cert.pub
      IdentitiesOnly yes
      StrictHostKeyChecking yes
  '';

  mkK8sForward = name: target: ''
    Host ${name}
      HostName ${wg.greennet}
      User agent-jump
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes
      SessionType none
      ExitOnForwardFailure yes
      LocalForward 127.0.0.1:6443 ${target}
  '';
  mkK8sForwardConf =
    c:
    lib.concatStringsSep "\n" (
      [ (mkK8sForward "k8s-${c.name}" "${c.api.clusterIp}:443") ]
      ++ map (
        n:
        mkK8sForward "k8s-${c.name}-${n}" "${
          (ipam.staticByName ipam.networks.${c.networks.service} n).ipAddress
        }:${toString c.api.port}"
      ) c.nodes
    );

  herdrSshAgentsConf = pkgs.writeText "herdr-agents.conf" ''
    # Managed by the infrastructure flake (services/herdr/_guest.nix) -- overwritten on VM boot.
    # Put custom SSH entries in ~/.ssh/config outside this include.

    Host agent-jump-greennet
      HostName ${wg.greennet}
      User agent-jump
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host greennet
      HostName ${wg.greennet}
      User agent-ro
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host greennet-ops
      HostName ${wg.greennet}
      User shamrock
      IdentityFile /run/secrets/ssh-agent-key
      CertificateFile ~/.ssh/certs/greennet-cert.pub
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    ${lib.concatMapStringsSep "\n" mkJumpTargetConf jumpTargets}

    # Cloud VMs: direct, over the internet.
    ${lib.concatMapStringsSep "\n" mkDirectConf cloudHosts}

    # Kubernetes API forwards: `ssh -f k8s-<cluster>` holds
    # 127.0.0.1:<port> open to the cluster's API (its announced
    # ClusterIP); `k8s-<cluster>-<node>` goes to one node's API server
    # directly, for before Cilium announces the ClusterIP.
    ${lib.concatMapStringsSep "\n" mkK8sForwardConf k8sClusters}
  '';

  # ── GitHub App identity ──────────────────────────────────
  #
  # Prints an installation token for the Shamrock Agents app
  # (shamrock.herdr.githubApp). Installation tokens last an hour; one is
  # cached per user in the runtime dir (tmpfs, 0700) and replaced once it
  # has under 15 minutes left, so a long push or `gh` session never starts
  # on a token about to expire. flock keeps parallel agents from minting
  # one each.
  #
  # Where the token comes from (since 2026-12-10, B2 of the OpenBao work):
  # with shamrock.herdr.githubTokens set, from OpenBao, which holds the
  # app's key (modules/kubernetes/apps/openbao-github.nix):
  #   the guest's Keycloak workload token --client_credentials--> Keycloak
  #   access token (aud openbao) --> auth/keycloak/login role herdr -->
  #   github/token/herdr, a permission set the caller can't widen.
  # The OpenBao token is never revoked: the GitHub token is a lease of it
  # and would be revoked at GitHub with it; it expires 5 minutes after the
  # GitHub token. Secrets stay out of argv (curl reads the assertion from
  # its file, jq takes the JWT from the environment, the OpenBao token goes
  # in a 0600 header file).
  # Until the app key is gone from /run/secrets, an OpenBao failure falls
  # back to minting with it locally, with a warning: the pre-OpenBao path
  # (gh-token), which replaced the operator's own `gh auth login` (a PAT
  # with repo, workflow, gist and read:org scopes) on 2026-12-04.
  tokens = cfg.githubTokens;
  herdrGhToken = pkgs.writeShellApplication {
    name = "herdr-gh-token";
    runtimeInputs = [
      pkgs.gh-token
      pkgs.jq
      pkgs.curl
      pkgs.util-linux
      pkgs.coreutils
    ];
    text = ''
      key=/run/secrets/github-app-key
      dir="''${XDG_RUNTIME_DIR:-/tmp/herdr-gh-token-$(id -u)}"
      [ -d "$dir" ] || mkdir -m 0700 "$dir"
      cache="$dir/herdr-gh-token.json"
      exec 9>"$cache.lock"
      flock 9
      if [ -s "$cache" ] \
        && jq -e --argjson now "$(date +%s)" \
          '(.expires_at | fromdateiso8601) - $now > 900' "$cache" >/dev/null 2>&1; then
        jq -r .token "$cache"
        exit 0
      fi
      umask 077

      from_openbao() {
        ${
          if tokens == null then
            "return 1"
          else
            ''
              local hdr="$dir/openbao.hdr" bao
              JWT="$(curl -fsS --max-time 20 ${lib.escapeShellArg tokens.keycloakTokenUrl} \
                --data-urlencode grant_type=client_credentials \
                --data-urlencode client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
                --data-urlencode client_assertion@${lib.escapeShellArg tokens.keycloakTokenPath} \
                | jq -er .access_token)" || { echo "herdr-gh-token: no access token from Keycloak" >&2; return 1; }
              export JWT
              bao="$(jq -n '{role: "${tokens.role}", jwt: env.JWT}' \
                | curl -fsS --max-time 20 -X POST --data @- ${tokens.openbaoUrl}/v1/auth/keycloak/login \
                | jq -er .auth.client_token)" || { unset JWT; echo "herdr-gh-token: no OpenBao login" >&2; return 1; }
              unset JWT
              printf 'X-Vault-Token: %s\n' "$bao" >"$hdr"
              unset bao
              if ! curl -fsS --max-time 30 -H @"$hdr" ${tokens.openbaoUrl}/v1/github/token/${tokens.permissionSet} \
                  | jq -e '{token: .data.token, expires_at: .data.expires_at}' >"$cache.new"; then
                rm -f "$hdr" "$cache.new"
                echo "herdr-gh-token: OpenBao minted no GitHub token" >&2
                return 1
              fi
              rm -f "$hdr"
            ''
        }
      }

      if ! from_openbao; then
        if [ ! -r "$key" ]; then
          echo "herdr-gh-token: no token from OpenBao, and no app key to fall back on" >&2
          exit 1
        fi
        ${lib.optionalString (
          tokens != null
        ) ''echo "herdr-gh-token: falling back to the local app key" >&2''}
        gh-token generate \
          --app-id ${cfg.githubApp.id} \
          --installation-id ${cfg.githubApp.installationId} \
          --key "$key" > "$cache.new"
      fi
      mv "$cache.new" "$cache"
      jq -r .token "$cache"
    '';
  };
  # git's credential helper protocol: answer `get` with the app
  # token (an installation token authenticates as user
  # x-access-token), ignore `store` and `erase`.
  herdrGitCredential = pkgs.writeShellApplication {
    name = "herdr-git-credential";
    text = ''
      [ "''${1:-}" = get ] || exit 0
      cat >/dev/null
      # Assigned first, so a failed mint fails the helper (errexit)
      # instead of answering with an empty password.
      token="$(${herdrGhToken}/bin/herdr-gh-token)"
      printf 'username=x-access-token\npassword=%s\n' "$token"
    '';
  };
  # gh with the app token in GH_TOKEN, which gh prefers over any
  # stored login. No fallback to a stored login: if the token
  # can't be minted, gh fails rather than quietly acting as
  # someone else. An explicit GH_TOKEN is left alone.
  herdrGh = pkgs.writeShellScriptBin "gh" ''
    if [ -z "''${GH_TOKEN:-}" ]; then
      GH_TOKEN="$(${herdrGhToken}/bin/herdr-gh-token)" || exit 1
      export GH_TOKEN
    fi
    exec ${pkgs.gh}/bin/gh "$@"
  '';

  # Fleet host keys (keys/default.nix), pinned so SSH from herdr checks them
  # instead of trusting whatever answers first (`accept-new`, until
  # 2026-12-05). Matched by the address ssh connects to, and by name.
  knownHosts = {
    greennet = {
      hostNames = [
        "greennet"
        wg.greennet
      ];
      publicKey = keys.hostKeys.greennet;
    };
  }
  // lib.listToAttrs (
    map (t: {
      name = t.hostname;
      value = {
        hostNames = [
          t.hostname
          t.ipAddress
        ];
        publicKey = keys.hostKeys.${t.hostname};
      };
    }) (jumpTargets ++ cloudHosts)
  )
  // lib.genAttrs kubevirtHosts (name: {
    hostNames = [ name ];
    publicKey = keys.hostKeys.${name};
  });
in
{
  imports = [
    ./_home.nix
    (import ./_agents.nix { inherit ipam; })
  ];

  options.shamrock.herdr = {
    llmBaseUrl = lib.mkOption {
      type = lib.types.str;
      description = "OpenAI-compatible base URL of the LiteLLM gateway, as reached from this platform.";
    };
    whereAmI = lib.mkOption {
      type = lib.types.str;
      description = "Where herdr runs, completing \"You are running inside …\" in the agents' guide.";
    };
    isolation = lib.mkOption {
      type = lib.types.str;
      description = "One sentence on what stops herdr reaching private networks directly, for the agents' guide.";
    };
    # The "Shamrock Agents" GitHub App, which git and gh act as (see
    # `herdr-gh-token`). Created by the operator on 2026-12-04 and installed
    # on ShamrockSystems/infrastructure only, with contents, pull requests
    # and issues (write) and metadata (read). Deliberately without checks,
    # statuses, workflows or administration: agents must not be able to
    # report CI results, edit Actions workflows, or change repository
    # settings. Its private key reaches the guest as
    # /run/secrets/github-app-key. None of these ids is secret.
    githubTokens = lib.mkOption {
      description = ''
        Where herdr-gh-token gets the app's installation tokens: OpenBao's
        GitHub engine, logging in with the guest's Keycloak workload token.
        null: minted locally from /run/secrets/github-app-key.
      '';
      default = null;
      type = lib.types.nullOr (
        lib.types.submodule {
          options = {
            openbaoUrl = lib.mkOption {
              type = lib.types.str;
              description = "OpenBao's address, https://...";
            };
            keycloakTokenUrl = lib.mkOption {
              type = lib.types.str;
              description = "Keycloak's token endpoint, for the client_credentials exchange.";
            };
            keycloakTokenPath = lib.mkOption {
              type = lib.types.str;
              description = "The guest's Keycloak workload-identity token (the client assertion), readable by the agent user.";
            };
            role = lib.mkOption {
              type = lib.types.str;
              default = "herdr";
              description = "OpenBao's keycloak login role.";
            };
            permissionSet = lib.mkOption {
              type = lib.types.str;
              default = "herdr";
              description = "The GitHub engine's permission set (github/token/<set>).";
            };
          };
        }
      );
    };
    githubApp = lib.mkOption {
      type = lib.types.attrsOf lib.types.str;
      description = "The GitHub App git and gh act as: id, installationId, botUserId, slug.";
      default = {
        id = "6068588";
        installationId = "189245581";
        # The app's bot user, for the noreply address that links commits to it.
        botUserId = "365081080";
        slug = "shamrock-agents";
      };
    };
  };

  config = {
    # Point-to-point WireGuard overlay to greennet. Declared as plain
    # networkd units (same pattern as slzb-mr3u / nut-node) so a
    # missing secret never prevents eth0 from coming up.
    systemd.network.netdevs."40-${wg.interface}" = {
      netdevConfig = {
        Name = wg.interface;
        Kind = "wireguard";
      };
      wireguardConfig = {
        PrivateKeyFile = "/run/secrets/wg-herdr-private-key";
        RouteTable = "main";
      };
      wireguardPeers = [
        {
          PublicKey = wg.greennetPublicKey;
          PresharedKeyFile = "/run/secrets/wg-herdr-preshared-key";
          Endpoint = "${ipam.transit.greennet}:${toString wg.listenPort}";
          AllowedIPs = [ "${wg.greennet}/32" ];
          PersistentKeepalive = 25;
        }
      ];
    };

    systemd.network.networks."40-${wg.interface}" = {
      matchConfig.Name = wg.interface;
      address = [ "${wgPeer.ipAddress}/32" ];
      linkConfig.RequiredForOnline = "no";
    };

    time.timeZone = "America/New_York";
    i18n.defaultLocale = "en_US.UTF-8";

    # POSIX bash login shell: herdr-core's SSH transport invokes
    # `sh -c '...'` expecting zero stdout/stderr noise on login, and
    # coding agents expect POSIX sh/bash for tool execution.
    # `linger = true` keeps `herdr-core` and all agent PTYs alive
    # after SSH disconnects and laptop sleep/shutdown.
    users.users.shamrock = {
      uid = 1000;
      isNormalUser = true;
      group = "users";
      extraGroups = [ "wheel" ];
      linger = true;
      openssh.authorizedKeys.keys = [
        keys.shamrock
        keys.herdrMobilePixel10
      ];
    };

    security.sudo.wheelNeedsPassword = false;

    # ── Kubernetes API forward ──────────────────────────────────
    #
    # kubectl's default kubeconfig talks to 127.0.0.1:6443, which is
    # only open while an `ssh k8s-<cluster>` forward runs. Holding
    # it from a lingering user unit makes kubectl work with no
    # setup, and lets agents stop it without sudo when they need
    # the port for a per-node forward (`k8s-<cluster>-<node>`).
    # It reads the managed alias file from the store rather than
    # ~/.ssh/config, so it does not race herdr-seed-config at boot.
    # Keepalives notice a dead path (greennet reboot, wg-herdr
    # rekey) within ~45 s; Restart reconnects, never giving up, and
    # ExitOnForwardFailure makes it retry while a manual forward
    # holds the port.
    systemd.user.services.k8s-api-forward = {
      description = "Kubernetes API forward to ${k8sDefaultCluster.name} on 127.0.0.1:6443";
      wantedBy = [ "default.target" ];
      unitConfig.StartLimitIntervalSec = 0;
      serviceConfig = {
        ExecStart = lib.escapeShellArgs [
          "${pkgs.openssh}/bin/ssh"
          "-F"
          "${herdrSshAgentsConf}"
          "-N"
          "-o"
          "BatchMode=yes"
          "-o"
          "ServerAliveInterval=15"
          "-o"
          "ServerAliveCountMax=3"
          "k8s-${k8sDefaultCluster.name}"
        ];
        Restart = "always";
        RestartSec = "10s";
      };
    };

    # ── Nix & dynamic binary compatibility inside the VM ────────
    nix = {
      settings = {
        # nix-ninja, used to build LLVM one compilation unit at a time,
        # turns each object into a content-addressed dynamic derivation, so
        # the daemon has to accept those features. mkForce, not the mkDefault
        # this used to be: ../../base.nix sets the same option fleet-wide as
        # a plain string, which silently won (herdr reported only
        # "nix-command flakes").
        experimental-features = lib.mkForce [
          "nix-command"
          "flakes"
          "dynamic-derivations"
          "ca-derivations"
          "recursive-nix"
        ];
        # Append the store capability nix-ninja builds each object through
        # to whatever the platform already advertises. The builder RPC is a
        # system feature, not an experimental one: without it the daemon
        # rejects every per-object derivation with "missing system features".
        system-features = lib.mkAfter [ "builder-rpc-v0" ];
        trusted-users = [
          "root"
          "@wheel"
        ];
        # Cap local build fan-out on an 8-vCPU interactive VM: defaults
        # (`max-jobs = auto`, `cores = 0`) let one build spawn 8×8 jobs.
        # nix-ninja overrides this per invocation (shamrock is trusted):
        # one derivation is one compiler, so the cap would serialise a build.
        max-jobs = 2;
        cores = 4;
      };
      channel.enable = false;
    };

    # ── Memory & OOM protection ───────────────────────────────────
    # On 2026-12-09 (16 GiB, no swap) herdr hit an OOM on nix-eval-jobs and
    # later wedged in page-cache thrashing: TCP :22 accepted connections, but
    # sshd never sent a banner and qemu-guest-agent timed out (the same failure
    # mode nixbot hit at 16 GiB on 2026-12-07).
    #
    # Unlike nixbot, user workloads here run under herdr-core inside
    # user@1000.service, so cgroup-wide killers like systemd-oomd would wipe out
    # every active agent PTY at once. Instead:
    #   - zramSwap (25% = 6 GiB zstd) lets cold anonymous pages compress in
    #     RAM without Ceph RBD swap I/O, keeping executable pages (sshd,
    #     qemu-ga) from thrashing.
    #   - earlyoom kills only the single highest-oom_score process once
    #     MemAvailable drops below 5% (SIGTERM) / 2% (SIGKILL) regardless of
    #     remaining zram, biasing away from sshd/qemu-ga/herdr-core/systemd and
    #     toward evaluators/compilers.
    #   - system.slice keeps a 512M MemoryMin floor (64M each for sshd and
    #     qemu-guest-agent, plus OOMScoreAdjust = -900); user.slice is capped
    #     at 22G so user work always leaves 2 GiB for the kernel and system
    #     daemons; nix-daemon is capped at 12G with MemorySwapMax = 0 so a
    #     runaway build OOM-kills inside its own cgroup without filling zram.
    zramSwap = {
      enable = true;
      memoryPercent = 25;
    };

    services.earlyoom = {
      enable = true;
      freeMemThreshold = 5;
      freeMemKillThreshold = 2;
      freeSwapThreshold = 100;
      freeSwapKillThreshold = 100;
      extraArgs = [
        "--avoid"
        "^(sshd.*|qemu-ga|herdr-core|systemd.*)$"
        "--prefer"
        "^(nix-eval-jobs|nix|iets|cc1plus|c[+][+]|rustc|ld|lld)$"
      ];
    };

    systemd.slices.system.sliceConfig.MemoryMin = "512M";
    systemd.slices.user.sliceConfig.MemoryMax = "22G";
    systemd.services = {
      sshd.serviceConfig = {
        MemoryMin = "64M";
        OOMScoreAdjust = -900;
      };
      qemu-guest-agent.serviceConfig = {
        MemoryMin = "64M";
        OOMScoreAdjust = -900;
      };
      nix-daemon.serviceConfig = {
        MemoryMax = "12G";
        MemorySwapMax = "0";
      };
    };

    programs.nix-ld.enable = true;

    # Commits made by agents in herdr are attributed to them, not to
    # the operator. System-wide (/etc/gitconfig), so it holds for
    # every agent and survives a fresh home. The address is the
    # app's bot noreply address, which GitHub links to the app.
    # herdr-seed-config strips the operator's old identity and gh
    # helper from ~/.gitconfig, which would otherwise win.
    #
    # The credential helper list starts with "" to drop any helper
    # set earlier, so pushes over https only ever use the app.
    programs.git = {
      enable = true;
      config = {
        user = {
          name = "Shamrock Agents";
          email = "${cfg.githubApp.botUserId}+${cfg.githubApp.slug}[bot]@users.noreply.github.com";
        };
        credential."https://github.com".helper = [
          ""
          "${herdrGitCredential}/bin/herdr-git-credential"
        ];
      };
    };

    # Keep global npm installs (including `pi install npm:...`) on
    # persistent /home/shamrock instead of the read-only /nix/store
    # nodejs prefix, and expose user-installed CLIs on PATH.
    environment.localBinInPath = true;
    environment.sessionVariables = {
      NPM_CONFIG_PREFIX = "$HOME/.local/npm";
      PATH = [ "$HOME/.local/npm/bin" ];
      # Every cluster's standing kubeconfig (read-only RBAC, since
      # 2026-12-16), then its time-bounded admin grant if the operator
      # pushed one (`just k8s agent-grant`; kubectl skips a missing
      # file), as context shamrock-agents-admin@<cluster>. The
      # standing ones come first, so they stay the default context.
      # Each talks to 127.0.0.1:6443, the local end of
      # `ssh k8s-<cluster>` (held by `k8s-api-forward` below).
      KUBECONFIG = lib.concatStringsSep ":" (
        map (c: "/run/secrets/kubeconfig-${c.name}") k8sClusters
        ++ map (c: "${home}/.kube/${c.name}-admin.yaml") k8sClusters
      );
    };

    # ── Herdr core + coding agents + developer toolchain ────────
    environment.systemPackages = with pkgs; [
      # Persistent terminal runtime (`hc` / `herdr-core`)
      unstable.herdr-core

      # Coding agents (claude-code 2.1.327+, pi 1.5.2+, and opencode
      # speak OSC 7501 natively for Herdr's agent status sidebar)
      unstable.claude-code
      unstable.antigravity-cli
      unstable.pi-coding-agent
      unstable.opencode

      # Core dev tools agents rely on
      git
      # gh, as the app (see herdrGh)
      herdrGh
      herdrGhToken
      ripgrep
      fd
      jq
      yq-go
      curl
      wget
      just
      neovim
      tmux
      nushell
      nodejs
      bun
      python3
      uv
      gcc
      gnumake
      pkg-config
      nixfmt
      btop
      unzip
      gnutar
      gzip
      openssh
      wireguard-tools
      libsecret

      # Kubernetes clusters (see KUBECONFIG above)
      kubectl
      kubernetes-helm
      cilium-cli
      # KubeVirt's client, at the cluster's version
      # (modules/kubernetes/virtctl.nix)
      inputs.self.packages.x86_64-linux.virtctl
    ];

    programs.ssh.knownHosts = knownHosts;

    # sshd; the platform says where the host key lives (it must survive a
    # rebuild, or every client sees a changed key).
    services.openssh = {
      enable = true;
      settings = {
        PasswordAuthentication = false;
        KbdInteractiveAuthentication = false;
      };
    };
    networking.firewall.allowedTCPPorts = [ 22 ];

    # ── The home directory (./_home.nix) ──────────────────────────
    shamrock.herdr.home = {
      directories = [
        {
          path = ".ssh";
          mode = "0700";
        }
        {
          path = ".ssh/config.d";
          mode = "0700";
        }
        {
          path = ".ssh/certs";
          mode = "0700";
        }
      ];
      files.".ssh/config.d/herdr-agents.conf" = {
        source = herdrSshAgentsConf;
        mode = "0600";
      };
      preScript = ''
        # git and gh authenticate as the GitHub App. Strip what
        # `gh auth login` / `gh auth setup-git` left in ~/.gitconfig (the
        # operator's credential helper) and the old identity, both of which
        # would override /etc/gitconfig.
        if [ -e "$home/.gitconfig" ]; then
          for key in \
            credential.https://github.com.helper \
            credential.https://gist.github.com.helper \
            user.name \
            user.email; do
            git config --file "$home/.gitconfig" --unset-all "$key" || true
          done
          git config --file "$home/.gitconfig" --remove-section credential.https://github.com 2>/dev/null || true
          git config --file "$home/.gitconfig" --remove-section credential.https://gist.github.com 2>/dev/null || true
        fi

        # ~/.ssh/config is the user's; it only has to include ours.
        if [ ! -e "$home/.ssh/config" ]; then
          printf 'Include ~/.ssh/config.d/*.conf\n' > "$home/.ssh/config"
          chmod 0600 "$home/.ssh/config"
        elif ! grep -qF 'Include ~/.ssh/config.d/*.conf' "$home/.ssh/config"; then
          tmp="$(mktemp "$home/.ssh/config.XXXXXX")"
          {
            printf 'Include ~/.ssh/config.d/*.conf\n\n'
            cat "$home/.ssh/config"
          } > "$tmp"
          chmod 0600 "$tmp"
          mv "$tmp" "$home/.ssh/config"
        fi
      '';
    };

    # The home directory belongs to the user even when it is a mount: a
    # freshly formatted data disk's root is root:root 0755, which left the
    # user unable to write their own home on the KubeVirt VM's first boot
    # (2026-12-05; the MicroVM's share was created as 1000:100 by
    # dandelion0). tmpfiles runs after local mounts, so this applies to the
    # mounted disk, and `d` fixes an existing directory's owner and mode.
    systemd.tmpfiles.rules = [ "d ${home} 0700 ${cfg.home.user} users -" ];

    # Writes the home directory's managed files (./_home.nix) at every boot,
    # so IPAM, tool and doc changes reach the agents with the next restart.
    systemd.services.herdr-seed-config = {
      description = "Write the flake-managed files in ${home}";
      wantedBy = [ "multi-user.target" ];
      unitConfig.RequiresMountsFor = [ home ];
      serviceConfig = {
        Type = "oneshot";
        User = cfg.home.user;
        Group = "users";
        ExecStart = lib.getExe cfg.home.script;
      };
    };

    # A fresh home gets the infrastructure checkout, over https as the app.
    # Never touches an existing one.
    systemd.services.herdr-clone-infrastructure = {
      description = "Clone ShamrockSystems/infrastructure into ${home}/work if missing";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      unitConfig = {
        RequiresMountsFor = [ "${home}/work" ];
        ConditionPathExists = "!${home}/work/infrastructure";
      };
      path = [ config.programs.git.package ];
      environment.HOME = home;
      serviceConfig = {
        Type = "oneshot";
        User = cfg.home.user;
        Group = "users";
        ExecStart = "${config.programs.git.package}/bin/git clone https://github.com/ShamrockSystems/infrastructure.git ${home}/work/infrastructure";
      };
    };
  };
}
