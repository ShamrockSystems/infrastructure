# hellebore0 -- rack compute node 0 (U15-U17), the first of three planned
# hellebore nodes. Replaces an old Talos v1.10.1 install with plain NixOS,
# brought to parity with the rest of the fleet first; the cluster workload
# lands here later.
#
# Three NICs, one per server VLAN, each untagged on its own Arista access port
# (ipam switches.arista.accessPorts), each addressed .20 from IPAM so the node
# keeps the same last octet on all three networks:
#
#   enp5s0    r8169 onboard 1G   10:ff:e0:c3:a3:a4  Et1   VLAN 30  shamrock-internet
#   enp6s0f0  X540-AT2 port 0    1a:4b:24:aa:f6:ad  Et17  VLAN 40  shamrock-cluster
#   enp6s0f1  X540-AT2 port 1    1a:4b:24:aa:f6:ae  Et20  VLAN 50  shamrock-storage
#
# The X540's MACs have the locally-administered bit set, but they are what
# the card's EEPROM holds (addr_assign_type 0, permanent), not random per
# boot, so they are safe to match on.
#
# TODO(verify): which X540 port is cabled to Et17 and which to Et20 is assumed
# from port order, not observed -- all three links were down at install time
# because the Arista ports were not yet configured. After `just arista-apply`,
# `networkctl lldp` on this host names the Arista port each NIC sees; swap the
# two MACs below if they disagree.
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
    ];

    nixos =
      let
        # "10.30.0.0/24" -> "24"
        prefixLen = cidr: builtins.elemAt (builtins.split "/" cidr) 2;
        addressOn = net: "${(ipam.staticByName net "hellebore0").ipAddress}/${prefixLen net.ipv4}";

        internet = ipam.networks.shamrock-internet;
        cluster = ipam.networks.shamrock-cluster;
        storage = ipam.networks.shamrock-storage;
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
        # default route; cluster and storage are on-link only (no internet by
        # design, and routing them through the Arista would be pointless).
        # DNS and NTP are greennet's transit address, as on dandelion0.
        # Matched by permanent MAC, not name -- see the header.
        networking.useNetworkd = true;
        networking.useDHCP = false;
        networking.networkmanager.enable = false;
        networking.timeServers = [ ipam.transit.greennet ];

        systemd.network.networks = {
          "10-internet" = {
            matchConfig.PermanentMACAddress = "10:ff:e0:c3:a3:a4";
            address = [ (addressOn internet) ];
            gateway = [ internet.gateway ];
            dns = [ ipam.transit.greennet ];
            linkConfig.RequiredForOnline = "routable";
          };
          "20-cluster" = {
            matchConfig.PermanentMACAddress = "1a:4b:24:aa:f6:ad";
            address = [ (addressOn cluster) ];
            linkConfig.RequiredForOnline = "no";
          };
          "30-storage" = {
            matchConfig.PermanentMACAddress = "1a:4b:24:aa:f6:ae";
            address = [ (addressOn storage) ];
            linkConfig.RequiredForOnline = "no";
          };
        };
      };
  };
}
