# what is broken.
#
# Reached from outside over SSH through a Cloudflare tunnel whose connector
# runs here:
#
#   outside  dandelion0.shamrock.systems -> Cloudflare edge -> Access
#                                        -> tunnel -> ssh://127.0.0.1:22
#
# Access is the front door: only the operator's identity gets a session, so
# sshd is not offered to the internet at large. Clients connect with
#
#   Host dandelion0.shamrock.systems
#     ProxyCommand cloudflared access ssh --hostname %h
#
# The tunnel is remotely configured, like Home Assistant's and Transit
# Tracker's: the ingress below is the source of truth and the connector needs
# only its token. That token is created out of band and pasted into sops --
# reading it back through the provider would write a live credential into
# OpenTofu state.
{
  cloudflare,
  den,
  ipam,
  secrets,
  ...
}:
let
  inherit (cloudflare) zones account;

  sshName = "dandelion0.shamrock.systems";

  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.dandelion0_ssh";
in
{
  den.aspects.dandelion0 = {
    includes = [
      den.aspects.bare-metal
      den.aspects.llama-server
      den.aspects.strata-server
      den.aspects.llm-gateway
      den.aspects.agent-ro
      den.aspects.cephfs-dandelion
      # CI deploys it on every change (../../aspects/deploy-target.nix).
      den.aspects.deploy-target
      den.aspects.monitoring-agent
      den.aspects.monitoring-dandelion0
    ];

    nixos =
      { config, pkgs, ... }:
      let
        net = ipam.networks.shamrock-internet;
        self = ipam.staticByName net "dandelion0";
        # "10.30.0.0/24" -> "24"
        prefixLen = cidr: builtins.elemAt (builtins.split "/" cidr) 2;
      in
      {
        imports = [ ./_hardware-configuration.nix ];

        time.timeZone = "America/New_York";

        i18n.defaultLocale = "en_US.UTF-8";
        i18n.extraLocaleSettings = {
          LC_ADDRESS = "en_US.UTF-8";
          LC_IDENTIFICATION = "en_US.UTF-8";
          LC_MEASUREMENT = "en_US.UTF-8";
          LC_MONETARY = "en_US.UTF-8";
          LC_NAME = "en_US.UTF-8";
          LC_NUMERIC = "en_US.UTF-8";
          LC_PAPER = "en_US.UTF-8";
          LC_TELEPHONE = "en_US.UTF-8";
          LC_TIME = "en_US.UTF-8";
        };

        # ── GPUs ──────────────────────────────────────────────────────────
        #
        # Pascal is past the end of NVIDIA's support: the 580 branch is the
        # last driver that knows it, and nixpkgs' stable/production have moved
        # on to 595. Following stable would leave all four cards without a
        # driver, so the package is pinned to the legacy branch. The open
        # kernel modules need Turing or newer, so these use the proprietary
        # ones.
        nixpkgs.config.allowUnfree = true;
        hardware.graphics.enable = true;
        # Headless, but this is still the switch that loads the driver.
        services.xserver.videoDrivers = [ "nvidia" ];
        hardware.nvidia = {
          open = false;
          package = config.boot.kernelPackages.nvidiaPackages.legacy_580;
        };

        # IOMMU in passthrough: with full translation, peer-to-peer DMA between
        # the cards faults in AMD-Vi and the copies corrupt or hang. Host
        # devices get identity mappings instead; VFIO can still isolate.
        boot.kernelParams = [ "iommu=pt" ];

        # CUDA everywhere, compiled for these cards: 6.1 is the P40s and the
        # P4000. 6.0 was the P100, replaced on 2026-11-30; dropping it changes
        # every CUDA derivation, so it goes with the next deliberate rebuild. CUDA 13 dropped Pascal as a target; this
        # works because nixpkgs' default cudaPackages is still 12.x.
        nixpkgs.config.cudaSupport = true;
        nixpkgs.config.cudaCapabilities = [
          "6.0"
          "6.1"
        ];

        environment.systemPackages = with pkgs; [
          vim
          wget
          git
          htop
          nvtopPackages.nvidia
          # llama.cpp comes from the llama-server aspect, pinned newer than
          # nixpkgs' and built for this board.
          smartmontools
        ];

        # ── Bulk storage ──────────────────────────────────────────────────
        #
        # A secondhand 2 TB Seagate BarraCuda (ST2000DM008) as a holding area
        # for models and datasets -- things that can be downloaded again, so
        # it is not backed up. It came in with ~16k power-on hours and clean
        # SMART (no reallocated, pending or uncorrectable sectors). It is SMR:
        # fine for large files written once and read many times, slow under
        # sustained random rewrites.
        #
        # disko declares only this disk; the root SSD stays in
        # hardware-configuration.nix, so disko's destroy/format scripts for
        # this host can touch nothing else. Addressed by-id, as on greennet:
        # the sd* letters are not stable across boots.
        disko.devices.disk.bulk = {
          device = "/dev/disk/by-id/ata-ST2000DM008-2FR102_ZFL46XJP";
          type = "disk";
          content = {
            type = "gpt";
            partitions.bulk = {
              size = "100%";
              content = {
                type = "filesystem";
                format = "ext4";
                # No root-reserved blocks: it isn't a root fs, and the default
                # 5% would hold back ~100 GB.
                extraArgs = [
                  "-L"
                  "bulk"
                  "-m"
                  "0"
                ];
                mountpoint = "/data";
                mountOptions = [
                  "noatime"
                  # A missing or dead data disk shouldn't drop a headless box
                  # into emergency mode.
                  "nofail"
                  "x-systemd.device-timeout=10s"
                ];
              };
            };
          };
        };

        # Writable by the operator without sudo. The ownership lives on the
        # filesystem itself, so a tmpfiles run that races ahead of the nofail
        # mount at boot only touches the empty mountpoint underneath.
        systemd.tmpfiles.rules = [ "d /data 0775 shamrock users -" ];

        # Models read at random (the MoE experts and Engram table of
        # DeepSeek-V4.1-Flash, llama-server.nix) and large files that loaded
        # slowly from the SMR HDD (Qwen3.8-Flash-Next's active quant and MTP
        # head, and Strata's pack/MTP state, moved 2026-12-16) live on a 1 TB
        # NVMe (PCIe 41:00.0, Gen3 x4), added 2026-12-15. It was formatted by
        # hand as a whole-disk ext4 (mkfs.ext4 -L models-nvme -m 0
        # /dev/nvme0n1), so it is mounted by label rather than laid out by
        # disko. Owned by shamrock.
        fileSystems."/nvme" = {
          device = "/dev/disk/by-label/models-nvme";
          fsType = "ext4";
          options = [
            "noatime"
            "nofail"
            "x-systemd.device-timeout=10s"
          ];
        };

        # The disk is used; catch it degrading early.
        services.smartd.enable = true;

        # ── Nix ───────────────────────────────────────────────────────────
        #
        # Closures arrive built and unsigned from the workstation; the
        # deploying user has to be allowed to import them. Same as the NUT
        # nodes, for the same reason.
        nix.settings.trusted-users = [ "@wheel" ];

        # ── Networking ────────────────────────────────────────────────────
        #
        # The onboard NIC only, matched by its burned-in MAC: an interface
        # name is up to udev and the kernel, and a match that misses leaves
        # the link silent. The NanoKVM's USB gadget NICs are left unmanaged --
        # the KVM hands out its own DHCP there, and a second default route
        # through it is not wanted. The 5GbE USB NIC (f4:4d:ad:07:98:6b) is on
        # shamrock-storage, configured with the CephFS mount it exists for
        # (../../aspects/services/cephfs-dandelion.nix).
        #
        # Static, from IPAM: shamrock-internet has no DHCP. DNS and NTP are
        # greennet's transit address, the one it serves the Arista's networks
        # on.
        networking.useNetworkd = true;
        networking.useDHCP = false;
        networking.networkmanager.enable = false;
        networking.timeServers = [ ipam.transit.greennet ];
        systemd.network.networks."10-uplink" = {
          matchConfig.PermanentMACAddress = "30:9c:23:64:e9:83";
          address = [ "${self.ipAddress}/${prefixLen net.ipv4}" ];
          gateway = [ net.gateway ];
          dns = [ ipam.transit.greennet ];
          linkConfig.RequiredForOnline = "routable";
        };

        # The firewall stays on nftables, as it has been since the herdr
        # MicroVM (its NAT and isolation rules, retired 2026-12) turned it
        # on, and `agent-diag nft` reads it.
        networking.nftables.enable = true;

        # ── SSH tunnel ────────────────────────────────────────────────────
        #
        # Keys only. Access already gates who reaches sshd from outside, but
        # a password prompt behind it would still be one more thing to guess,
        # and the operator's key is declared fleet-wide (shamrock.nix).
        services.openssh.settings = {
          PasswordAuthentication = false;
          KbdInteractiveAuthentication = false;
        };

        sops.secrets."cloudflared/token" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "cloudflared-ssh.service" ];
        };

        # cloudflared takes its token from the environment; passing it as an
        # argument would put it in /proc/*/cmdline for every user to read.
        sops.templates."cloudflared-ssh.env" = {
          content = ''
            TUNNEL_TOKEN=${config.sops.placeholder."cloudflared/token"}
          '';
          restartUnits = [ "cloudflared-ssh.service" ];
        };

        systemd.services.cloudflared-ssh = {
          description = "Cloudflare tunnel for SSH to dandelion0";
          wantedBy = [ "multi-user.target" ];
          after = [
            "network-online.target"
            "sshd.service"
          ];
          wants = [ "network-online.target" ];
          serviceConfig = {
            DynamicUser = true;
            EnvironmentFile = config.sops.templates."cloudflared-ssh.env".path;
            ExecStart = "${pkgs.cloudflared}/bin/cloudflared --no-autoupdate --metrics 127.0.0.1:0 tunnel run";
            Restart = "always";
            RestartSec = "5s";

            NoNewPrivileges = true;
            PrivateTmp = true;
            PrivateDevices = true;
            ProtectSystem = "strict";
            ProtectHome = true;
            RestrictAddressFamilies = [
              "AF_INET"
              "AF_INET6"
              "AF_UNIX"
            ];
            RestrictNamespaces = true;
            LockPersonality = true;
            SystemCallArchitectures = "native";
          };
        };

        # Nothing is opened in the firewall: the tunnel dials out.
      };

    cloudflare = {
      resource.cloudflare_zero_trust_tunnel_cloudflared.dandelion0_ssh = {
        account_id = account;
        name = "dandelion0-ssh";
        # Remotely configured, so the ingress below is the source of truth and
        # the connector needs no local config file -- only its token.
        config_src = "cloudflare";
        # tunnel_secret is deliberately unset: a remotely configured tunnel
        # authenticates its connector with a token, and setting a secret here
        # would put one in state for nothing.
      };

      resource.cloudflare_zero_trust_tunnel_cloudflared_config.dandelion0_ssh = {
        account_id = account;
        tunnel_id = "\${${tunnel}.id}";
        config.ingress = [
          {
            hostname = sshName;
            service = "ssh://127.0.0.1:22";
          }
          # cloudflared requires a terminating rule; without it the config is
          # rejected. Anything not matched above is not ours to serve.
          { service = "http_status:404"; }
        ];
      };

      # A tunnel CNAME has to be proxied -- an unproxied .cfargotunnel.com name
      # resolves to nothing a client can reach.
      resource.cloudflare_dns_record.shamrock_systems_dandelion0_cname = {
        zone_id = zones."shamrock.systems";
        name = sshName;
        type = "CNAME";
        content = "\${${tunnel}.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      # The account's first Access policy, so named for who it admits rather
      # than for this app: anything else that is operator-only can reuse it.
      # The identity comes from Keycloak, the only provider in
      # modules/tofu/cloudflare/_terranix/idps.nix; this checks the address it
      # vouches for, so the Keycloak user's email must be this address.
      resource.cloudflare_zero_trust_access_policy.operator = {
        account_id = account;
        name = "Operator";
        decision = "allow";
        include = [ { email.email = "me@greencappuccino.net"; } ];
      };

      resource.cloudflare_zero_trust_access_application.dandelion0_ssh = {
        account_id = account;
        name = "dandelion0 SSH";
        type = "self_hosted";
        domain = sshName;
        session_duration = "24h";
        # Keycloak is the only IdP (modules/tofu/cloudflare/_terranix/idps.nix): skip the picker.
        allowed_idps = [ "\${cloudflare_zero_trust_access_identity_provider.idp_keycloak.id}" ];
        auto_redirect_to_identity = true;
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
