# Persistent coding-agent MicroVM on dandelion0, running herdr-core (`hc`) so
# remote agent sessions survive client laptops closing, sleeping, or powering
# off.
#
# Architecture:
#   - Client (`herdr-desktop` on hawthorn) connects over SSH to `herdr-core`
#     inside this MicroVM. The remote `herdr-core` owns all PTYs, spaces, tabs,
#     and agent lifecycles; `users.users.shamrock.linger = true` keeps it alive
#     with zero active SSH sessions.
#   - Isolation: runs under cloud-hypervisor on a host-internal NAT bridge
#     (`br-microvm`, 10.200.0.0/24). dandelion0's nftables forward filter allows
#     the VM to reach greennet DNS/NTP (10.200.0.10 -> 10.20.0.0), the
#     `wg-herdr` WireGuard overlay port on greennet, and the internet, while
#     rejecting all other RFC1918 traffic so agents cannot poke home devices,
#     BMCs, switches, or UPSes. dandelion0's input rules allow LiteLLM (:8080)
#     and explicitly reject direct SSH (:22) from `br-microvm`; all internal
#     agent SSH and NanoKVM MCP access rides `wg-herdr` and terminates on
#     greennet (`agent-ro`, `agent-jump`, `nanokvm-mcp-proxy`).
#   - Shared Nix store + hybrid storage: mounts host `/nix/store` read-only via
#     virtiofs so the VM does not duplicate packages on dandelion0's 108 GB root
#     SSD, paired with a 16 GiB sparse ext4 writable overlay on `/data/agents`
#     (`/nix/.rw-store`) so agents can run `nix develop` / `nix shell`. Agent
#     state and credentials (`/home/shamrock`) and SSH host keys live on the SSD
#     under `/var/lib/herdr-vm` for fast random I/O; larger repos live on
#     `/data/agents/work` mounted at `~/work`.
#   - Non-CUDA pkgs: dandelion0 sets `nixpkgs.config.cudaSupport = true`
#     globally for llama.cpp/Strata. Passing a separate non-CUDA pkgs instance
#     to the MicroVM avoids triggering CUDA rebuilds for ordinary CLI tools.
#   - Scoped secrets share: exposes ONLY `llm-api-key`, `ssh-agent-key`, and
#     the `wg-herdr` WireGuard keys via a read-only virtiofs share
#     (`/run/secrets`) with per-file ownership matching guest UIDs (never
#     `/run/secrets/rendered`), and pre-seeds Pi's `~/.pi/agent/models.json`
#     and `~/.ssh/config.d/herdr-agents.conf`.
#   - Memory budget: Strata holds ~85 GiB of dandelion0's 125 GiB RAM. The VM
#     gets 12 GiB max with `balloon = true` (which enables virtio free-page
#     reporting on cloud-hypervisor so idle pages return to the host).
#   - Remote reachability:
#       home LAN:   `herdr-lan` (ProxyJump dandelion0 -> 10.200.0.10)
#       anywhere:   `herdr.shamrock.systems` (rides dandelion0's existing
#                   Cloudflare tunnel behind the `operator` Access policy)
{ inputs, ... }:
let
  ipam = import ../../../ipam;
  zones = import ../../../tf/cloudflare/zones.nix;
  account = import ../../../tf/cloudflare/account.nix;

  mvm = ipam.microvm;
  vm = mvm.hosts.herdr;
  wg = ipam.agentOverlay;
  wgPeer = wg.peers.herdr;
  dandelion0 = ipam.staticByName ipam.networks.shamrock-internet "dandelion0";
  nutNodes = ipam.networks.shamrock-power.peers ++ ipam.networks.shamrock-power.members;
  sshName = "herdr.shamrock.systems";
  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.dandelion0_ssh";
in
{
  den.aspects.herdr-vm = {
    nixos =
      {
        config,
        pkgs,
        lib,
        ...
      }:
      let
        # Dedicated non-CUDA package set for the MicroVM, with `pkgs.unstable`
        # matching ~/nixos's overlay pattern so we get current herdr-core and
        # OSC-7501-capable coding agents without pulling CUDA into the guest.
        vmPkgs = import inputs.nixpkgs {
          system = "x86_64-linux";
          config.allowUnfree = true;
          overlays = [
            (final: _prev: {
              unstable = import inputs.nixpkgs-unstable {
                system = final.stdenv.hostPlatform.system;
                config.allowUnfree = true;
              };
            })
          ];
        };

        piModelsJson = pkgs.writeText "pi-models.json" (
          let
            # Both Strata (serve/frontend.py) and llama-server natively parse
            # `chat_template_kwargs` (`enable_thinking`, `reasoning_effort`),
            # and LiteLLM passes `chat_template_kwargs` through unchanged.
            # Using `chat-template` mode ensures thinking=off sends an explicit
            # `enable_thinking: false` instead of omitting the parameter (which
            # would make Strata fall back to its template default of `xhigh`).
            qwenCompat = {
              supportsDeveloperRole = false;
              thinkingFormat = "chat-template";
              chatTemplateKwargs = {
                enable_thinking = {
                  "$var" = "thinking.enabled";
                };
                reasoning_effort = {
                  "$var" = "thinking.effort";
                  omitWhenOff = true;
                };
              };
            };
          in
          builtins.toJSON {
            "$schema" = "https://pi.dev/schemas/models.schema.json";
            providers.dandelion0 = {
              name = "dandelion0 LiteLLM";
              baseUrl = "http://${mvm.gateway}:8080/v1";
              api = "openai-completions";
              # Read at runtime from the read-only host secret share so the key
              # never enters the Nix store or ~/.pi/agent/models.json.
              apiKey = "!cat /run/secrets/llm-api-key";
              authHeader = true;
              models = [
                {
                  id = "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata";
                  name = "Qwen3.8 Flash Next (Strata 2xP40)";
                  reasoning = true;
                  contextWindow = 131072;
                  maxTokens = 32768;
                  compat = qwenCompat;
                }
                {
                  id = "Qwen3.5-9B-UD-Q4_K_XL";
                  name = "Qwen3.5 9B (P4000)";
                  reasoning = true;
                  contextWindow = 98304;
                  maxTokens = 16384;
                  compat = qwenCompat;
                }
              ];
            };
          }
        );

        piSettingsJson = pkgs.writeText "pi-settings.json" (
          builtins.toJSON {
            defaultProvider = "dandelion0";
            defaultModel = "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata";
          }
        );

        herdrTemplateClaude = pkgs.writeText "claude.md" ''
          ---
          description: Claude Code interactive coding agent
          command: claude
          ---
          You are running inside a persistent Herdr terminal on dandelion0.
          If a parent agent assigned this task, report back with `hc send` when done or blocked.
        '';

        herdrTemplateAgy = pkgs.writeText "agy.md" ''
          ---
          description: Antigravity CLI interactive coding agent
          command: agy
          ready: quiet
          ---
          You are running inside a persistent Herdr terminal on dandelion0.
          If a parent agent assigned this task, report back with `hc send` when done or blocked.
        '';

        herdrTemplatePi = pkgs.writeText "pi.md" ''
          ---
          description: Pi coding agent backed by dandelion0 Qwen3.8-Flash-Next (Strata)
          command: pi
          ---
          You are running inside a persistent Herdr terminal on dandelion0 using the local Qwen3.8-Flash-Next model.
          If a parent agent assigned this task, report back with `hc send` when done or blocked.
        '';

        # Managed SSH client aliases for the fleet, included from ~/.ssh/config.
        # Plain hostnames (`greennet`, `dandelion0`, `nut-*`) use Tier 0
        # read-only `agent-ro`; `<host>-ops` aliases use Tier 2 short-lived
        # SSH CA certificates pushed by `just agent-grant <host> [ttl]`.
        jumpTargets = [
          {
            hostname = "dandelion0";
            ipAddress = dandelion0.ipAddress;
          }
        ]
        ++ nutNodes;

        mkJumpTargetConf = t: ''
          Host ${t.hostname}
            HostName ${t.ipAddress}
            User agent-ro
            ProxyJump agent-jump-greennet
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          Host ${t.hostname}-ops
            HostName ${t.ipAddress}
            User shamrock
            ProxyJump agent-jump-greennet
            IdentityFile /run/secrets/ssh-agent-key
            CertificateFile ~/.ssh/certs/${t.hostname}-cert.pub
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new
        '';

        herdrSshAgentsConf = pkgs.writeText "herdr-agents.conf" ''
          # Managed by herdr-vm.nix -- overwritten on VM boot.
          # Put custom SSH entries in ~/.ssh/config outside this include.

          Host agent-jump-greennet
            HostName ${wg.greennet}
            User agent-jump
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          Host greennet
            HostName ${wg.greennet}
            User agent-ro
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          Host greennet-ops
            HostName ${wg.greennet}
            User shamrock
            IdentityFile /run/secrets/ssh-agent-key
            CertificateFile ~/.ssh/certs/greennet-cert.pub
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          ${lib.concatMapStringsSep "\n" mkJumpTargetConf jumpTargets}
        '';
      in
      {
        imports = [ inputs.microvm.nixosModules.host ];

        # ── Host bridge, NAT, and isolation firewall ──────────────────────
        #
        # Separate host-local bridge rather than bridging dandelion0's physical
        # NIC: zero risk to 10-uplink during live switches, and nftables can
        # cleanly isolate the VM from every internal Shamrock/home subnet.
        systemd.network = {
          netdevs."20-br-microvm" = {
            netdevConfig = {
              Kind = "bridge";
              Name = mvm.bridge;
            };
          };
          networks."20-br-microvm" = {
            matchConfig.Name = mvm.bridge;
            address = [ "${mvm.gateway}/24" ];
            networkConfig.ConfigureWithoutCarrier = true;
          };
          networks."21-microvm-taps" = {
            matchConfig.Name = "vm-*";
            networkConfig.Bridge = mvm.bridge;
          };
        };

        boot.kernel.sysctl."net.ipv4.ip_forward" = 1;

        networking.nftables = {
          enable = true;
          tables.microvm-nat = {
            family = "ip";
            content = ''
              chain postrouting {
                type nat hook postrouting priority srcnat; policy accept;
                iifname "${mvm.bridge}" oifname != "${mvm.bridge}" masquerade
              }
            '';
          };
          tables.microvm-input = {
            family = "inet";
            content = ''
              chain input {
                type filter hook input priority filter; policy accept;
                # base.nix enables services.openssh.openFirewall globally
                # (TCP 22 on every interface). Explicitly reject SSH arriving
                # from the MicroVM bridge so herdr reaches dandelion0 only
                # through greennet's audited bastion over wg-herdr.
                iifname "${mvm.bridge}" tcp dport 22 reject
              }
            '';
          };
        };

        networking.firewall = {
          # Drop forwarded traffic by default so only explicitly permitted VM
          # egress leaves dandelion0.
          filterForward = true;
          interfaces.${mvm.bridge}.allowedTCPPorts = [ 8080 ];
          extraForwardRules = ''
            # Allow greennet DNS, NTP, and the wg-herdr WireGuard overlay;
            # reject every other RFC1918 destination so autonomous agents
            # cannot reach home, mgmt, oob, power, swmgmt, or Arista VLANs
            # directly without passing through greennet's policy choke point.
            iifname "${mvm.bridge}" ip daddr ${ipam.transit.greennet} tcp dport 53 accept
            iifname "${mvm.bridge}" ip daddr ${ipam.transit.greennet} udp dport { 53, 123, ${toString wg.listenPort} } accept
            iifname "${mvm.bridge}" ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 } reject
            iifname "${mvm.bridge}" accept
            oifname "${mvm.bridge}" ct state { established, related } accept
          '';
        };

        # ── Scoped host secret share for herdr ────────────────────────────
        #
        # Only explicitly enumerated secrets are materialized into
        # `/run/herdr-vm-secrets`, never `/run/secrets/rendered` (which also
        # holds cloudflared-ssh.env). Copied as regular files rather than
        # symlinks because virtiofsd's sandbox cannot follow symlinks outside
        # the shared directory.
        #
        # Directory mode is 0755 root:root so systemd-network (UID/GID 152 on
        # both dandelion0 and herdr) can traverse into it; per-file modes lock
        # each secret strictly to its consumer:
        #   - llm-api-key:            0440 root:users  (shamrock / Pi)
        #   - ssh-agent-key:          0400 1000:100    (OpenSSH requires 0400/0600)
        #   - wg-herdr-{private,preshared}-key: 0400 152:152 (systemd-network)
        systemd.services.herdr-vm-secrets = {
          description = "Materialize scoped secrets for the herdr MicroVM";
          before = [ "microvm-virtiofsd@herdr.service" ];
          wantedBy = [ "microvm-virtiofsd@herdr.service" ];
          serviceConfig = {
            Type = "oneshot";
            RemainAfterExit = true;
          };
          script = ''
            install -d -m 0755 -o root -g root /run/herdr-vm-secrets
            install -m 0440 -o root -g users \
              ${config.sops.secrets."llama-server/api-key".path} \
              /run/herdr-vm-secrets/llm-api-key
            install -m 0400 -o 1000 -g 100 \
              ${config.sops.secrets."herdr/ssh-agent-key".path} \
              /run/herdr-vm-secrets/ssh-agent-key
            install -m 0400 -o 152 -g 152 \
              ${config.sops.secrets."wireguard/herdr/private-key".path} \
              /run/herdr-vm-secrets/wg-herdr-private-key
            install -m 0400 -o 152 -g 152 \
              ${config.sops.secrets."wireguard/herdr/preshared-key".path} \
              /run/herdr-vm-secrets/wg-herdr-preshared-key
          '';
        };

        sops.secrets."llama-server/api-key".restartUnits = [ "herdr-vm-secrets.service" ];
        sops.secrets."herdr/ssh-agent-key" = {
          sopsFile = ../../../secrets/hosts/dandelion0.yaml;
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."wireguard/herdr/private-key" = {
          sopsFile = ../../../secrets/hosts/dandelion0.yaml;
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."wireguard/herdr/preshared-key" = {
          sopsFile = ../../../secrets/hosts/dandelion0.yaml;
          restartUnits = [ "herdr-vm-secrets.service" ];
        };

        # Hybrid storage layout:
        #   SSD: /var/lib/herdr-vm/{home,ssh} (under root-owned /var/lib so
        #        systemd-tmpfiles sees no unsafe ownership transitions)
        #   HDD: /data/agents/work (1.4 TiB free for repos) + sparse nix overlay
        # /data/agents stays owned by shamrock (same owner as /data, avoiding
        # an unsafe tmpfiles transition) with group `kvm` and mode 0775 so the
        # `microvm` user can create and open the writable Nix store image there.
        systemd.tmpfiles.rules = [
          "d /run/herdr-vm-secrets 0755 root root -"
          "d /var/lib/herdr-vm 0755 root root -"
          "d /var/lib/herdr-vm/ssh 0700 root root -"
          "d /var/lib/herdr-vm/home 0700 1000 100 -"
          "d /data/agents 0775 shamrock kvm -"
          "d /data/agents/work 0755 1000 100 -"
        ];

        # /data is mounted `nofail`; wait for it before launching virtiofsd or
        # the VM so the work share and writable Nix store volume are present.
        systemd.services."microvm-virtiofsd@herdr" = {
          after = [ "herdr-vm-secrets.service" ];
          wants = [ "herdr-vm-secrets.service" ];
          unitConfig.RequiresMountsFor = [ "/data" ];
        };
        systemd.services."microvm@herdr".unitConfig.RequiresMountsFor = [ "/data" ];

        microvm.autostart = [ "herdr" ];

        # ── Declarative MicroVM guest definition ──────────────────────────
        microvm.vms.herdr = {
          pkgs = vmPkgs;
          config =
            { pkgs, ... }:
            {
              system.stateVersion = "26.05";

              networking = {
                hostName = "herdr";
                useNetworkd = true;
                useDHCP = false;
                timeServers = [ ipam.transit.greennet ];
                firewall.allowedTCPPorts = [ 22 ];
              };

              systemd.network.networks."10-eth" = {
                matchConfig.MACAddress = vm.mac;
                address = [ "${vm.ipAddress}/24" ];
                gateway = [ mvm.gateway ];
                dns = [ ipam.transit.greennet ];
                linkConfig.RequiredForOnline = "routable";
              };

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

              # Ensure /run/secrets is mounted before networkd reads the
              # WireGuard key files.
              systemd.services.systemd-networkd = {
                after = [ "run-secrets.mount" ];
                wants = [ "run-secrets.mount" ];
              };

              time.timeZone = "America/New_York";
              i18n.defaultLocale = "en_US.UTF-8";

              # ── MicroVM hardware, shares, and writable store overlay ────
              microvm = {
                hypervisor = "cloud-hypervisor";
                vcpu = 6;
                mem = 12288;
                # Enables virtio free-page reporting on cloud-hypervisor so
                # unused guest pages return to dandelion0 (Strata headroom).
                balloon = true;
                # Lets cloud-hypervisor deliver systemd-notify readiness over vsock.
                vsock.cid = 3;

                interfaces = [
                  {
                    type = "tap";
                    id = "vm-herdr";
                    mac = vm.mac;
                  }
                ];

                shares = [
                  {
                    tag = "ro-store";
                    source = "/nix/store";
                    mountPoint = "/nix/.ro-store";
                    proto = "virtiofs";
                  }
                  {
                    tag = "persist-home";
                    source = "/var/lib/herdr-vm/home";
                    mountPoint = "/home/shamrock";
                    proto = "virtiofs";
                  }
                  {
                    tag = "persist-ssh";
                    source = "/var/lib/herdr-vm/ssh";
                    mountPoint = "/var/lib/ssh-host-keys";
                    proto = "virtiofs";
                  }
                  {
                    tag = "work";
                    source = "/data/agents/work";
                    mountPoint = "/home/shamrock/work";
                    proto = "virtiofs";
                  }
                  {
                    tag = "llm-secrets";
                    source = "/run/herdr-vm-secrets";
                    mountPoint = "/run/secrets";
                    proto = "virtiofs";
                    readOnly = true;
                  }
                ];

                # Overlay /nix/store with a sparse 16 GiB ext4 image on /data so
                # agents can run `nix develop` / `nix shell` / `nix flake check`
                # without touching dandelion0's host store or filling the SSD.
                writableStoreOverlay = "/nix/.rw-store";
                volumes = [
                  {
                    image = "/data/agents/herdr-nix-store-overlay.img";
                    mountPoint = "/nix/.rw-store";
                    size = 16384;
                    fsType = "ext4";
                    autoCreate = true;
                  }
                ];
              };

              # Mount order: /home/shamrock/work sits inside /home/shamrock.
              fileSystems."/home/shamrock".neededForBoot = false;
              fileSystems."/home/shamrock/work".depends = [ "/home/shamrock" ];
              fileSystems."/var/lib/ssh-host-keys".neededForBoot = true;
              fileSystems."/run/secrets".neededForBoot = true;

              # ── SSH, user, and lingering ────────────────────────────────
              #
              # Host key lives on the persistent share so VM rebuilds never
              # trigger SSH host-key-changed warnings.
              services.openssh = {
                enable = true;
                settings = {
                  PasswordAuthentication = false;
                  KbdInteractiveAuthentication = false;
                };
                hostKeys = [
                  {
                    path = "/var/lib/ssh-host-keys/ssh_host_ed25519_key";
                    type = "ed25519";
                  }
                ];
              };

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
                openssh.authorizedKeys.keys = [ (import ../../../keys).shamrock ];
              };

              security.sudo.wheelNeedsPassword = false;

              # ── Nix & dynamic binary compatibility inside the VM ────────
              nix = {
                settings = {
                  experimental-features = [
                    "nix-command"
                    "flakes"
                  ];
                  trusted-users = [
                    "root"
                    "@wheel"
                  ];
                };
                channel.enable = false;
              };

              programs.nix-ld.enable = true;

              # Keep global npm installs (including `pi install npm:...`) on
              # persistent /home/shamrock instead of the read-only /nix/store
              # nodejs prefix, and expose user-installed CLIs on PATH.
              environment.localBinInPath = true;
              environment.sessionVariables = {
                NPM_CONFIG_PREFIX = "$HOME/.local/npm";
                PATH = [ "$HOME/.local/npm/bin" ];
              };

              # ── Herdr core + coding agents + developer toolchain ────────
              environment.systemPackages = with pkgs; [
                # Persistent terminal runtime (`hc` / `herdr-core`)
                unstable.herdr-core

                # Coding agents (claude-code 2.1.327+ and pi 1.5.2+ speak
                # OSC 7501 natively for Herdr's agent status sidebar)
                unstable.claude-code
                unstable.antigravity-cli
                unstable.pi-coding-agent

                # Core dev tools agents rely on
                git
                gh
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
              ];

              # ── Seed Pi model config, SSH aliases & Herdr templates ─────
              #
              # User-editable files (models.json, templates, ~/.ssh/config) are
              # seeded without clobbering customizations; the fleet SSH include
              # (~/.ssh/config.d/herdr-agents.conf) is refreshed on every boot
              # so IPAM host additions propagate automatically.
              systemd.services.herdr-seed-config = {
                description = "Seed Pi LLM config, SSH aliases, and Herdr templates for shamrock";
                wantedBy = [ "multi-user.target" ];
                after = [ "home-shamrock.mount" ];
                requires = [ "home-shamrock.mount" ];
                serviceConfig = {
                  Type = "oneshot";
                  User = "shamrock";
                  Group = "users";
                };
                script = ''
                  mkdir -p /home/shamrock/.pi/agent /home/shamrock/.config/herdr-core/templates /home/shamrock/.local/npm/bin
                  mkdir -p /home/shamrock/.ssh/config.d /home/shamrock/.ssh/certs
                  chmod 0700 /home/shamrock/.ssh /home/shamrock/.ssh/config.d /home/shamrock/.ssh/certs

                  cp ${herdrSshAgentsConf} /home/shamrock/.ssh/config.d/herdr-agents.conf
                  chmod 0600 /home/shamrock/.ssh/config.d/herdr-agents.conf

                  if [ ! -e /home/shamrock/.ssh/config ]; then
                    printf 'Include ~/.ssh/config.d/*.conf\n' > /home/shamrock/.ssh/config
                    chmod 0600 /home/shamrock/.ssh/config
                  elif ! grep -qF 'Include ~/.ssh/config.d/*.conf' /home/shamrock/.ssh/config; then
                    tmp="$(mktemp /home/shamrock/.ssh/config.XXXXXX)"
                    {
                      printf 'Include ~/.ssh/config.d/*.conf\n\n'
                      cat /home/shamrock/.ssh/config
                    } > "$tmp"
                    chmod 0600 "$tmp"
                    mv "$tmp" /home/shamrock/.ssh/config
                  fi

                  if [ ! -e /home/shamrock/.pi/agent/models.json ]; then
                    cp ${piModelsJson} /home/shamrock/.pi/agent/models.json
                    chmod 0644 /home/shamrock/.pi/agent/models.json
                  fi

                  if [ ! -e /home/shamrock/.pi/agent/settings.json ]; then
                    cp ${piSettingsJson} /home/shamrock/.pi/agent/settings.json
                    chmod 0644 /home/shamrock/.pi/agent/settings.json
                  fi

                  if [ ! -e /home/shamrock/.config/herdr-core/templates/claude.md ]; then
                    cp ${herdrTemplateClaude} /home/shamrock/.config/herdr-core/templates/claude.md
                    chmod 0644 /home/shamrock/.config/herdr-core/templates/claude.md
                  fi

                  if [ ! -e /home/shamrock/.config/herdr-core/templates/agy.md ]; then
                    cp ${herdrTemplateAgy} /home/shamrock/.config/herdr-core/templates/agy.md
                    chmod 0644 /home/shamrock/.config/herdr-core/templates/agy.md
                  fi

                  if [ ! -e /home/shamrock/.config/herdr-core/templates/pi.md ]; then
                    cp ${herdrTemplatePi} /home/shamrock/.config/herdr-core/templates/pi.md
                    chmod 0644 /home/shamrock/.config/herdr-core/templates/pi.md
                  fi
                '';
              };
            };
        };
      };

    # ── Cloudflare DNS + Access for away-from-home SSH ────────────────────
    #
    # Reuses dandelion0's existing `dandelion0_ssh` tunnel (the ingress rule
    # lives in modules/aspects/dandelion0.nix alongside dandelion0's own rule)
    # and the shared `operator` Access policy, so no new tunnel token is needed.
    terranix = {
      resource.cloudflare_dns_record.shamrock_systems_herdr_cname = {
        zone_id = zones."shamrock.systems";
        name = sshName;
        type = "CNAME";
        content = "\${${tunnel}.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      resource.cloudflare_zero_trust_access_application.herdr_ssh = {
        account_id = account;
        name = "herdr MicroVM SSH";
        type = "self_hosted";
        domain = sshName;
        session_duration = "24h";
        policies = [
          {
            id = "\${cloudflare_zero_trust_access_policy.operator.id}";
            precedence = 1;
          }
        ];
      };
    };
  };
}
