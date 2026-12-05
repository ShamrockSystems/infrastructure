# Persistent coding-agent MicroVM on dandelion0, running herdr-core (`hc`) so
# remote agent sessions survive client laptops closing, sleeping, or powering
# off.
#
# This file is the platform: dandelion0's side (bridge, NAT, isolation
# firewall, secrets share, storage) and the MicroVM's hardware, shares and
# store overlay. What herdr *is* (the agent user, toolchain, coding agents,
# GitHub App identity, fleet SSH, home directory) is ./_guest.nix, which
# does not care what runs it.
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
#     SSD, paired with a 256 GiB sparse ext4 writable overlay on `/data/agents`
#     (`/nix/.rw-store`) so agents can run `nix develop` / `nix shell`. The
#     overlay is recreated empty every time the VM process starts (see the
#     volume definition for why). Agent
#     state and credentials (`/home/shamrock`) and SSH host keys live on the SSD
#     under `/var/lib/herdr-vm` for fast random I/O; larger repos live on
#     `/data/agents/work` mounted at `~/work`.
#   - Non-CUDA pkgs: dandelion0 sets `nixpkgs.config.cudaSupport = true`
#     globally for llama.cpp/Strata. Passing a separate non-CUDA pkgs instance
#     to the MicroVM avoids triggering CUDA rebuilds for ordinary CLI tools.
#   - Scoped secrets share: exposes ONLY `llm-api-key`, `ssh-agent-key`, the
#     `wg-herdr` WireGuard keys, the GitHub App key, and one admin kubeconfig
#     per Kubernetes cluster (`kubeconfig-<cluster>`) via a read-only
#     virtiofs share (`/run/secrets`) with per-file ownership matching guest
#     UIDs (never `/run/secrets/rendered`).
#   - Memory budget: Strata holds ~85 GiB of dandelion0's 125 GiB RAM. The VM
#     gets 12 GiB max with `balloon = true` (which enables virtio free-page
#     reporting on cloud-hypervisor so idle pages return to the host).
#   - Remote reachability: `herdr-lan` (ProxyJump dandelion0 -> 10.200.0.10),
#     from home or over WARP. The `herdr.shamrock.systems` Access hostname on
#     dandelion0's tunnel was removed on 2026-12-04, unused.
{
  inputs,
  ipam,
  keys,
  secrets,
  config,
  lib,
  ...
}:
let
  mvm = ipam.microvm;
  vm = mvm.hosts.herdr;
  wg = ipam.agentOverlay;
  # Kubernetes clusters the agents get an admin kubeconfig for, created on
  # hawthorn with `just k8s agent-kubeconfig <cluster>` into dandelion0's
  # sops file.
  k8sClusters = builtins.attrValues ipam.kubernetes.clusters;
  herdrStoreOverlayImage = "/data/agents/herdr-nix-store-overlay.img";
  guest = import ./_guest.nix {
    inherit inputs ipam keys;
    kubevirtHosts = builtins.attrNames (
      lib.filterAttrs (n: h: h ? kubevirt && keys.hostKeys ? ${n}) config.den.hosts.x86_64-linux
    );
  };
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
      {
        imports = [
          inputs.microvm.nixosModules.host
          {
            sops.secrets = builtins.listToAttrs (
              map (c: {
                name = "herdr/kubeconfig-${c.name}";
                value = {
                  sopsFile = secrets + "/hosts/dandelion0.yaml";
                  restartUnits = [ "herdr-vm-secrets.service" ];
                };
              }) k8sClusters
            );
          }
        ];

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
        #   - github-app-key:         0400 1000:100    (herdr-gh-token)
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
            install -m 0400 -o 1000 -g 100 \
              ${config.sops.secrets."herdr/github-app-key".path} \
              /run/herdr-vm-secrets/github-app-key
            ${lib.concatMapStringsSep "\n" (c: ''
              install -m 0400 -o 1000 -g 100 \
                ${config.sops.secrets."herdr/kubeconfig-${c.name}".path} \
                /run/herdr-vm-secrets/kubeconfig-${c.name}
            '') k8sClusters}
          '';
        };

        sops.secrets."llama-server/api-key".restartUnits = [ "herdr-vm-secrets.service" ];
        sops.secrets."herdr/ssh-agent-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."wireguard/herdr/private-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."wireguard/herdr/preshared-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."herdr/github-app-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };

        # Hybrid storage layout:
        #   SSD: /var/lib/herdr-vm/{home,ssh} (under root-owned /var/lib so
        #        systemd-tmpfiles sees no unsafe ownership transitions)
        #   HDD: /data/agents/work (1.4 TiB free for repos) + sparse nix overlay
        #        (recreated on every VM start; see `microvm@herdr` below)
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
        #
        # Delete the writable Nix store overlay image before each VM start, so
        # microvm-run's createVolumesScript makes a fresh sparse one at the
        # configured size. Nothing useful is lost: the guest's root (and with
        # it /nix/var/nix/db) is tmpfs, so after a restart every path in the
        # upper layer is unregistered and Nix will never reuse it. It deletes
        # and rebuilds/re-substitutes instead. Before this reset, the old 16 GiB
        # image filled with those orphans (2026-11-21: 15 GiB, 18k paths, every
        # sampled one invalid), which no in-guest GC could see.
        # The reset only runs when the cloud-hypervisor process starts (host
        # boot, a deploy that changes the VM, `systemctl restart microvm@herdr`).
        # A reboot from inside the guest that the hypervisor handles in-process
        # skips it.
        systemd.services."microvm@herdr" = {
          unitConfig.RequiresMountsFor = [ "/data" ];
          serviceConfig.ExecStartPre = [
            "${pkgs.coreutils}/bin/rm -f ${herdrStoreOverlayImage}"
          ];
        };

        microvm.autostart = [ "herdr" ];

        # ── Declarative MicroVM guest definition ──────────────────────────
        microvm.vms.herdr = {
          # A non-CUDA package set: dandelion0 sets
          # `nixpkgs.config.cudaSupport = true` globally for llama.cpp and
          # Strata, which would rebuild ordinary CLI tools with CUDA here.
          pkgs = import inputs.nixpkgs {
            system = "x86_64-linux";
            config.allowUnfree = true;
          };
          config = {
            imports = [ guest ];

            system.stateVersion = "26.05";

            shamrock.herdr = {
              llmBaseUrl = "http://${mvm.gateway}:8080/v1";
              whereAmI = "the `herdr` persistent coding-agent MicroVM on `dandelion0` (`${vm.ipAddress}` on `${mvm.bridge}`, `${wg.peers.herdr.ipAddress}` on `${wg.interface}`)";
              isolation = "Direct RFC1918 traffic (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`) from `herdr` is rejected by `dandelion0`'s firewall, and `greennet` drops all L3 forwarding off `${wg.interface}`.";
            };

            networking = {
              hostName = "herdr";
              useNetworkd = true;
              useDHCP = false;
              timeServers = [ ipam.transit.greennet ];
            };

            systemd.network.networks."10-eth" = {
              matchConfig.MACAddress = vm.mac;
              address = [ "${vm.ipAddress}/24" ];
              gateway = [ mvm.gateway ];
              dns = [ ipam.transit.greennet ];
              linkConfig.RequiredForOnline = "routable";
            };

            # Ensure /run/secrets is mounted before networkd reads the
            # WireGuard key files.
            systemd.services.systemd-networkd = {
              after = [ "run-secrets.mount" ];
              wants = [ "run-secrets.mount" ];
            };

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

              # Overlay /nix/store with a sparse 256 GiB ext4 image on /data
              # (HDD) so agents can run `nix develop` / `nix shell` /
              # `nix flake check` without touching dandelion0's host store or
              # filling the SSD. Sparse, so it only costs what is written; the
              # host recreates it empty on every VM start (see the
              # `microvm@herdr` ExecStartPre above).
              #
              # Don't run `nix-collect-garbage` in the guest. Host store paths
              # seen through the lower layer aren't in the guest's database,
              # so GC "deletes" them by writing whiteouts that hide them. If
              # the overlay fills up between restarts, restart the VM.
              #
              # A virtiofs directory as the upper layer ("unbounded") was
              # rejected: overlayfs needs trusted xattrs and other features
              # that virtiofs doesn't reliably provide for an upper dir.
              writableStoreOverlay = "/nix/.rw-store";
              volumes = [
                {
                  image = herdrStoreOverlayImage;
                  mountPoint = "/nix/.rw-store";
                  size = 262144;
                  fsType = "ext4";
                  autoCreate = true;
                }
              ];
            };

            # Mount order: /home/shamrock/work sits inside /home/shamrock.
            fileSystems."/home/shamrock".neededForBoot = false;
            fileSystems."/home/shamrock/work".depends = [ "/home/shamrock" ];
            fileSystems."/var/lib/ssh-host-keys".neededForBoot = true;

            # Host key lives on the persistent share so VM rebuilds never
            # trigger SSH host-key-changed warnings.
            services.openssh.hostKeys = [
              {
                path = "/var/lib/ssh-host-keys/ssh_host_ed25519_key";
                type = "ed25519";
              }
            ];

            nix.settings = {
              # Builds unpack on the writable store volume (256 GiB,
              # sparse, recreated each VM start), not the default /tmp,
              # which is the guest's root tmpfs: ~5.9 GB of RAM that
              # agents and every build share. Builds kept overflowing it:
              # istioctl's tests (2026-12-02, worked around with doCheck =
              # false in modules/kubernetes/node/_overlay.nix) and a
              # KubeVirt guest's disk image (2026-12-04). A bigger tmpfs
              # was rejected: it is RAM, and the 12 GiB here is all
              # Strata leaves. The volume is a sparse image on
              # dandelion0's SMR /data, so big builds are slower than in
              # RAM, but they finish.
              build-dir = "/nix/.rw-store/build";
            };
            # And a build directory in RAM (the root tmpfs), for builds
            # known to fit that the volume makes slow: writing a VM disk
            # image onto the SMR-backed volume ran past 18 minutes against
            # 45 s here, peaking at 3.4 GB (2026-12-04). Ask for it per
            # build, `--option build-dir /var/lib/nix-build-ram`, as
            # `just k8s vm-install` does. Root-owned because Nix refuses a
            # world-writable build-dir, which rules out /tmp itself.
            systemd.tmpfiles.rules = [
              "d /nix/.rw-store/build 0755 root root -"
              "d /var/lib/nix-build-ram 0755 root root -"
            ];
          };
        };
      };
  };
}
