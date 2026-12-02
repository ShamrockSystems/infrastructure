# hellebore0 -- rack compute node 0 (U15-U17), the first of three planned
# hellebore nodes and the first member of the hellebore Kubernetes cluster
# (./kubernetes, ipam.kubernetes.clusters.hellebore). Replaced an old Talos
# v1.10.1 install with plain NixOS.
#
# The X540's two 10G ports carry all three server VLANs; the 1G onboard is a
# spare. Addressed .20 (and ::20) from IPAM on every network, so the node
# keeps the same last octet everywhere:
#
#   trunk0     X540-AT2 port 1   1a:4b:24:aa:f6:ae  Et17  VLANs 30 + 40, both tagged
#     internet30                                          VLAN 30  shamrock-internet  MTU 1500
#     cluster40                                           VLAN 40  shamrock-cluster   MTU 9000
#   storage50  X540-AT2 port 0   1a:4b:24:aa:f6:ad  Et20  VLAN 50  shamrock-storage   MTU 9000
#   enp6s0     r8169 onboard 1G  10:ff:e0:c3:a3:a4  Et1   spare, unconfigured (Et1 stays in VLAN 30)
#              (enp5s0 while the HBA was out: the riser shifts its bus)
#
# Internet used to be on the 1G NIC. It moved onto the X540 so that what the
# cluster serves and fetches is not capped at 1G when greennet's link to the
# Arista is 10G (and Fios may go past 1G). Both VLANs are tagged, none
# native, because cluster40 needs a 9000-byte parent and an untagged VLAN 30
# would inherit that MTU on a 1500-byte network (see ipam serverPorts).
#
# The X540 ports are renamed by MAC (.link files) rather than left as
# enp6s0f*: the HBA's riser sits on the chipset, and putting it back
# renumbers the PCI buses behind it, which would rename the X540's ports and
# break every rule keyed on an interface name. The renames take effect at
# boot (udev), not at `switch`.
#
# The X540's MACs have the locally-administered bit set, but they are what
# the card's EEPROM holds (addr_assign_type 0, permanent), not random per
# boot, so they are safe to match on.
#
# The X540 ports cross over: port 1 goes to cluster and port 0 to storage, the
# reverse of port order. Observed from the live ISO on 2026-11-21 by putting
# each address on each port in turn: only this pairing got ARP replies from
# the Arista's VLAN 40 and 50 gateways (both 28:99:3a:7f:8d:6b).
# Physically, with the node racked, port 1 is the TOP port and port 0 the
# BOTTOM one: recabled top -> Et17, bottom -> Et20 on 2026-12-01, and after
# boot all three gateways answered on the expected interfaces, jumbo pings
# (8972 bytes, DF) included. The other hellebores share this hardware, so
# top = trunk should hold for them too, but check each card's MACs.
#
# Also seen at install, deliberately not configured:
#   - enp2s0f0u7 (48:da:35:6d:f7:4f, rndis_host): the NanoKVM PCIe's USB
#     gadget NIC. Left unmanaged, as on dandelion0 -- the KVM runs its own
#     DHCP there, and a second default route through it is not wanted.
#   - A GeForce GT 1030 (GP108). Display only; no driver is loaded for it.
#     Its option ROM is why Microsoft's keys are enrolled with ours.
#
# Secure Boot (./secure-boot.nix): TPM 2.0 is the AMD fTPM, and the firmware
# was in setup mode (no PK) at install, so lanzaboote enrolls its own keys on
# the reboot after first boot. CSM is disabled so the Secure Boot menu shows.
#
# Virtualisation: SVM was off in the BIOS from the Talos days ("SVM disabled
# (by BIOS) in MSR_VM_CR"); it is turned on, and kvm-amd loads, for KubeVirt
# or incus later.
{ den, ... }:
let
  ipam = import ../../ipam;
in
{
  den.aspects.hellebore0 = {
    includes = [
      den.aspects.bare-metal
      den.aspects.secure-boot
      den.aspects.agent-ro
      den.aspects.kubernetes
    ];

    nixos =
      let
        # "10.30.0.0/24" -> "24"
        prefixLen = cidr: builtins.elemAt (builtins.split "/" cidr) 2;
        addressOn = net: "${(ipam.staticByName net "hellebore0").ipAddress}/${prefixLen net.ipv4}";

        address6On = net: "${ipam.ulaStaticOf net (ipam.staticByName net "hellebore0")}/64";

        internet = ipam.networks.shamrock-internet;
        cluster = ipam.networks.shamrock-cluster;
        storage = ipam.networks.shamrock-storage;

        # Interface names are the cluster's (Cilium's device list is
        # cluster-wide), so every hellebore uses the same ones.
        ifs = (ipam.kubernetesClusterOf "hellebore0").interfaces;

        trunkMac = "1a:4b:24:aa:f6:ae";
        storageMac = "1a:4b:24:aa:f6:ad";

        # Static everywhere: router advertisements are off on the isolated
        # networks, and on shamrock-internet the address must be the one IPAM
        # and the Arista's BGP listen range expect, not a SLAAC one.
        static = {
          IPv6AcceptRA = false;
          LinkLocalAddressing = "ipv6";
        };
      in
      {
        imports = [ ../../hosts/hellebore0/hardware-configuration.nix ];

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
        # No swap -- this node is meant for Kubernetes, and the kubelet wants
        # swap off. Addressed by-id so the layout can only ever target this
        # drive.
        disko.devices.disk.nvme = {
          device = "/dev/disk/by-id/nvme-CT500P310SSD8_25184FE99A10";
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
  };
}
