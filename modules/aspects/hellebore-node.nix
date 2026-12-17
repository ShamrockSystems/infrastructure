# hellebore-node -- what every hellebore rack compute node shares (U9-U17;
# hellebore0..2). They are the same build -- Gigabyte B550 GAMING X V2,
# Ryzen 9 5900XT, 64 GB, a Crucial P310 boot NVMe, a dual-port X540-AT2, an
# LSI SAS3008 with six 2 TB SAS disks -- differing only in GPU SKU, so one
# aspect holds the disk layout and the network, and each node's own aspect
# (./hellebore0.nix, ./hellebore1.nix, ./hellebore2.nix) holds what was
# observed on that machine and what it includes.
#
# Per-host facts are freeform attributes in ../hosts.nix, read off `host`:
#
#   hellebore.trunkMac    X540 port carrying VLANs 30 + 40, tagged (`trunk0`)
#   hellebore.storageMac  X540 port on VLAN 50 (`storage50`)
#   hellebore.nvme        /dev/disk/by-id name of the boot NVMe (disko)
#   hellebore.osdDisks    /dev/disk/by-id wwn-* names of the six HGST SAS
#                         disks, which Rook turns into OSDs. Read at cluster
#                         scope by ../kubernetes/apps/rook-ceph.nix, never
#                         by sdX letter (the NanoKVM's virtual disk moves the
#                         letters around).
#
# Addresses are each node's IPAM statics, the same last octet on
# shamrock-internet, -cluster and -storage.
#
# Both VLANs on the trunk are tagged, none native, because cluster40 needs a
# 9000-byte parent and an untagged VLAN 30 would inherit that MTU on a
# 1500-byte network (see ipam serverPorts). Internet rides the X540 rather
# than the 1G onboard so what the cluster serves and fetches is not capped at
# 1G.
#
# The X540 ports are renamed by MAC (.link files), not left as enp*s0f*: the
# HBA's riser sits on the chipset, and taking it out or putting it back
# renumbers the PCI buses behind it, which would rename the ports and break
# every rule keyed on an interface name. The renames take effect at boot
# (udev), not at `switch`. The X540 MACs have the locally-administered bit
# set but are what the card's EEPROM holds (addr_assign_type 0), so they are
# safe to match on.
#
# On every node seen so far, X540 port 1 (the TOP bracket position, racked)
# is the trunk and port 0 (BOTTOM) is storage -- the reverse of port order.
# Check each new node's pairing by LLDP from the live ISO before trusting it.
{ den, ipam, ... }:
let
in
{
  den.aspects.hellebore-node.includes = [
    # The node side of cluster apps: Ceph's firewall, kernel modules and
    # mon address (../kubernetes/apps/rook-ceph.nix), cert-manager's DNS
    # token (../kubernetes/apps/cert-manager.nix), the public-ingress
    # tunnel token (../kubernetes/apps/cloudflared.nix), Argo CD's GitHub
    # webhook secret (../kubernetes/apps/argocd.nix), attic's token
    # key and the nodes' substituter (../kubernetes/apps/nix-cache.nix), and
    # Keycloak's client secrets (../kubernetes/apps/keycloak.nix).
    den.aspects.rook-ceph-node
    den.aspects.cert-manager-node
    den.aspects.cloudflared-node
    den.aspects.argocd-node
    den.aspects.nix-cache-node
    den.aspects.keycloak-node
    den.aspects.transit-tracker-node
    # This node's TPM-sealed OpenBao unseal share and the unit that submits
    # it (../kubernetes/apps/openbao.nix).
    den.aspects.openbao-node
    den.aspects.grants-node
    # Alertmanager's Discord webhook and heartbeat URL
    # (../kubernetes/apps/alerting.nix). Off until the secrets exist:
    # shamrock.kubernetes.alerting.{discordWebhook,heartbeatUrl}.
    den.aspects.alerting-node
    den.aspects.projects-node
    # nixbot's remote builder (./nix-builder.nix).
    den.aspects.nix-builder
    # Push host metrics and journald to the cluster's ingest endpoint
    # (./monitoring-agent.nix); no inbound port is opened on the node.
    den.aspects.monitoring-agent
    # etcd, controller-manager, scheduler, containerd and boot-NVMe SMART
    # metrics on loopback (./monitoring-hellebore.nix).
    den.aspects.monitoring-hellebore
    # CI deploys the nodes one at a time with the safe switch
    # (./deploy-target.nix, ../ci/effects.nix deployNode).
    den.aspects.deploy-target
    (
      { host, ... }:
      {
        nixos =
          let
            # "10.30.0.0/24" -> "24"
            prefixLen = cidr: builtins.elemAt (builtins.split "/" cidr) 2;
            addressOn = net: "${(ipam.staticByName net host.hostName).ipAddress}/${prefixLen net.ipv4}";

            address6On = net: "${ipam.ulaStaticOf net (ipam.staticByName net host.hostName)}/64";

            internet = ipam.networks.shamrock-internet;
            cluster = ipam.networks.shamrock-cluster;
            storage = ipam.networks.shamrock-storage;

            # Interface names are the cluster's (Cilium's device list is
            # cluster-wide), so every hellebore uses the same ones, member of
            # the cluster yet or not.
            ifs = ipam.kubernetes.clusters.hellebore.interfaces;

            inherit (host.hellebore) trunkMac storageMac;

            # Static everywhere: router advertisements are off on the isolated
            # networks, and on shamrock-internet the address must be the one IPAM
            # and the Arista's BGP listen range expect, not a SLAAC one.
            static = {
              IPv6AcceptRA = false;
              LinkLocalAddressing = "ipv6";
            };
          in
          {
            imports = [ ../hosts/${host.hostName}/_hardware-configuration.nix ];

            # Argo CD's read-only deploy key for this repository is in
            # secrets/clusters/hellebore.yaml (`argocd/repo-key`, 2026-12-02);
            # see modules/kubernetes/node/bootstrap.nix.
            shamrock.kubernetes.argocd.repoKey = true;

            # Argo CD webhook secret
            shamrock.kubernetes.argocd.webhookSecret = true;

            # The public-ingress tunnel's token is there too
            # (`cloudflared/tunnel-token`, 2026-12-03); see
            # modules/kubernetes/apps/cloudflared.nix.
            shamrock.kubernetes.cloudflared.tunnelToken = true;

            # Alerting secrets
            shamrock.kubernetes.alerting.discordWebhook = true;
            shamrock.kubernetes.alerting.heartbeatUrl = true;

            # attic's token-signing key is there too
            # (`attic/token-rs256-secret-base64`, 2026-12-03); see
            # modules/kubernetes/apps/nix-cache.nix.
            shamrock.kubernetes.nixCache.tokenKey = true;

            # The grants service's Discord webhook URL is there too
            # (`grants/discord-webhook`, 2026-12-15); see
            # modules/kubernetes/apps/grants.nix.
            shamrock.kubernetes.grants.discordWebhook = true;
            # The cache exists and its key is in keys/default.nix.
            shamrock.kubernetes.nixCache.substitute = true;

            # Project Discord bot integration
            shamrock.kubernetes.projects.discordBot = true;

            # Project GitHub webhook secret
            shamrock.kubernetes.projects.githubWebhook = true;

            # Keycloak's edp admin client and Access client secrets are there
            # too (`keycloak/*`, 2026-12-03); see
            # modules/kubernetes/apps/keycloak.nix.
            shamrock.kubernetes.keycloak.secrets = true;

            # Transit Tracker's NJ TRANSIT credentials stay off until the
            # operator copies `transit-tracker/njt-{username,password}` into
            # secrets/clusters/hellebore.yaml; see
            # modules/kubernetes/apps/transit-tracker.nix.
            shamrock.kubernetes.transitTracker.secrets = true;

            time.timeZone = "America/New_York";
            i18n.defaultLocale = "en_US.UTF-8";

            # Closures arrive built and unsigned from the workstation; the
            # deploying user has to be allowed to import them, as on dandelion0.
            nix.settings.trusted-users = [ "@wheel" ];

            services.openssh.settings = {
              PasswordAuthentication = false;
              KbdInteractiveAuthentication = false;
            };

            # ── Disk ──────────────────────────────────────────────────────────
            #
            # The whole 500 GB Crucial P310: a 1G ESP and ext4 root for the rest.
            # No swap -- these nodes are meant for Kubernetes, and the kubelet
            # wants swap off. Addressed by-id (`host.hellebore.nvme`) so the
            # layout can only ever target that node's drive.
            disko.devices.disk.nvme = {
              device = "/dev/disk/by-id/${host.hellebore.nvme}";
              type = "disk";
              content = {
                type = "gpt";
                partitions = {
                  EFI = {
                    name = "EFI";
                    size = "1G";
                    type = "EF00";
                    content = {
                      type = "filesystem";
                      format = "vfat";
                      mountpoint = "/boot";
                      mountOptions = [
                        "fmask=0077"
                        "dmask=0077"
                      ];
                    };
                  };
                  root = {
                    name = "root";
                    size = "100%";
                    content = {
                      type = "filesystem";
                      format = "ext4";
                      mountpoint = "/";
                    };
                  };
                };
              };
            };

            # ── Networking ────────────────────────────────────────────────────
            #
            # Static, from IPAM: the Arista routes these VLANs and Kea does not
            # reach them, so there is no DHCP. Only shamrock-internet carries the
            # default routes; cluster and storage are on-link only (no internet by
            # design). DNS and NTP are greennet's transit addresses, as on
            # dandelion0. Matched by permanent MAC, not name -- see the header.
            networking.useNetworkd = true;
            networking.useDHCP = false;
            networking.networkmanager.enable = false;
            networking.timeServers = [ ipam.transit.greennet ];

            systemd.network.links = {
              "10-trunk0" = {
                matchConfig.PermanentMACAddress = trunkMac;
                linkConfig.Name = "trunk0";
              };
              "10-storage" = {
                matchConfig.PermanentMACAddress = storageMac;
                linkConfig.Name = ifs.storage;
              };
            };

            systemd.network.netdevs = {
              "20-internet30" = {
                netdevConfig = {
                  Kind = "vlan";
                  Name = ifs.service;
                  MTUBytes = toString internet.mtu;
                };
                vlanConfig.Id = internet.vlan;
              };
              "20-cluster40" = {
                netdevConfig = {
                  Kind = "vlan";
                  Name = ifs.node;
                  MTUBytes = toString cluster.mtu;
                };
                vlanConfig.Id = cluster.vlan;
              };
            };

            systemd.network.networks = {
              # The trunk itself carries no address, only the two VLANs. Its MTU
              # is the larger of theirs.
              "10-trunk0" = {
                matchConfig.PermanentMACAddress = trunkMac;
                vlan = [
                  ifs.service
                  ifs.node
                ];
                networkConfig = {
                  IPv6AcceptRA = false;
                  LinkLocalAddressing = "no";
                };
                linkConfig = {
                  MTUBytes = toString cluster.mtu;
                  RequiredForOnline = "carrier";
                };
              };
              "20-internet30" = {
                matchConfig.Name = ifs.service;
                address = [
                  (addressOn internet)
                  (address6On internet)
                ];
                gateway = [
                  internet.gateway
                  internet.ulaGateway
                ];
                dns = [
                  ipam.transit.greennet
                  ipam.transit.ulaGreennet
                ];
                networkConfig = static;
                linkConfig.RequiredForOnline = "routable";
              };
              "20-cluster40" = {
                matchConfig.Name = ifs.node;
                address = [
                  (addressOn cluster)
                  (address6On cluster)
                ];
                networkConfig = static;
                linkConfig.RequiredForOnline = "routable";
              };
              "30-storage50" = {
                matchConfig.PermanentMACAddress = storageMac;
                address = [
                  (addressOn storage)
                  (address6On storage)
                ];
                networkConfig = static;
                linkConfig = {
                  MTUBytes = toString storage.mtu;
                  RequiredForOnline = "no";
                };
              };
            };

            # nftables from the start, not the iptables default. Cilium still
            # writes its few iptables rules through iptables-nft, into its own
            # tables; ./kubernetes keeps NixOS from flushing them.
            networking.nftables.enable = true;
          };

      }
    )
  ];
}
