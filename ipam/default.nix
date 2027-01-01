# Central IPAM for the Shamrock estate.
#
# Deliberately a plain attrset with no NixOS/den dependencies, so anything can
# `import` it: greennet's router config, a future Arista config generator, k8s
# BGP/MetalLB pools, monitoring, documentation.
#
# It is also re-exported as the flake output `ipam` (see modules/outputs.nix).
#
# ## The scheme
#
# The VLAN id is the anchor for everything. The second IPv4 octet and the IPv6
# subnet id are both derived from it, so `10.40.*` is always VLAN 40, always
# `<prefix>:40::/64`. Each network reserves its whole 10.<vlan>.0.0/16 even when
# it currently only uses a /24, so growth never means renumbering.
#
# VLANs 70-99 are unallocated -- guest, IoT, cameras, lab. Above 99 a VLAN
# cannot have a GUA (see subnetIdOf), so 10.100-10.255 are effectively free
# of the scheme: 10.244-10.246 are the hellebore Kubernetes cluster's pods,
# services and load balancers (`kubernetes` below).
#
# ## Where gateways live
#
# `gatewayOn` says which box is the L3 gateway. The Arista 7050TX is the router
# for the shamrock VLANs and speaks BGP to greennet over a transit /31, so
# greennet never has an interface in those networks -- it learns them as routes.
# Only networks with `gatewayOn = "greennet"` become interfaces on greennet.
let
  # RFC 4193 ULA: fd + 40 random bits, generated once and pinned forever.
  # Stable internal addressing that survives Fios changing the delegated prefix.
  ulaPrefix48 = "fd91:c924:a9ee";

  # Fios delegates a /56 via DHCPv6-PD -> 256 /64s, subnet id = VLAN id.
  # Only networks with `internet = true` get a GUA; everything uses ULA.
  delegatedPrefixLength = 56;

  # With a /56 the subnet id is 8 bits -- two hex digits in the fourth hextet.
  #
  # systemd-networkd parses SubnetId= as *hexadecimal* (systemd.network(5)), so
  # handing it the VLAN id verbatim makes the hextet read the same as the VLAN:
  # VLAN 40 -> <prefix>:40::/64. No conversion, and the address, the VLAN id and
  # the IPv4 second octet all agree.
  #
  # This holds while VLAN ids stay <= 99: 0x99 = 153, inside the 8 bits a /56
  # leaves. A VLAN like 250 would be read as 0x250 and overflow.
  subnetIdOf = vlan: vlan;

  # --- EUI-64 -----------------------------------------------------------
  # The stable address a host forms under a /64 when it generates its
  # interface id from its MAC (RFC 4291 appendix A): flip the universal/local
  # bit, wedge ff:fe into the middle, done.
  #
  # This is here rather than hand-copied into a zone file because the MAC is
  # already pinned below -- so the address is a consequence of the lease, not
  # a second fact that can drift from it.
  #
  # It only holds for hosts told to use EUI-64. Modern stacks default to RFC
  # 7217 stable-privacy, which hashes a per-host secret and a per-prefix salt
  # and is therefore underivable by design. Home Assistant is set to eui64
  # explicitly (`ha network update enp5s0 --ipv6-addr-gen-mode eui64`).
  #
  # No lib here: this file takes no arguments so that both NixOS modules and
  # terranix modules can import it, which rules out lib.toHexString.
  hexDigits = "0123456789abcdef";
  hexValue = {
    "0" = 0;
    "1" = 1;
    "2" = 2;
    "3" = 3;
    "4" = 4;
    "5" = 5;
    "6" = 6;
    "7" = 7;
    "8" = 8;
    "9" = 9;
    "a" = 10;
    "b" = 11;
    "c" = 12;
    "d" = 13;
    "e" = 14;
    "f" = 15;
    "A" = 10;
    "B" = 11;
    "C" = 12;
    "D" = 13;
    "E" = 14;
    "F" = 15;
  };

  byteOf = s: hexValue.${builtins.substring 0 1 s} * 16 + hexValue.${builtins.substring 1 1 s};

  hexOf =
    n: builtins.substring (n / 16) 1 hexDigits + builtins.substring (n - (n / 16) * 16) 1 hexDigits;

  # Hextets are written without leading zeros, so "0216" is "216".
  stripZeros =
    s:
    if builtins.stringLength s > 1 && builtins.substring 0 1 s == "0" then
      stripZeros (builtins.substring 1 (builtins.stringLength s - 1) s)
    else
      s;

  eui64 =
    prefix: mac:
    let
      octets = builtins.filter builtins.isString (builtins.split ":" mac);
      b = map byteOf octets;
      at = builtins.elemAt b;
      hextets = [
        (hexOf (builtins.bitXor (at 0) 2) + hexOf (at 1))
        (hexOf (at 2) + "ff")
        ("fe" + hexOf (at 3))
        (hexOf (at 4) + hexOf (at 5))
      ];
    in
    if builtins.length octets != 6 then
      throw "ipam: '${mac}' is not a six-octet MAC, cannot derive an EUI-64 address"
    else
      "${prefix}:${builtins.concatStringsSep ":" (map stripZeros hextets)}";

  mkNetwork =
    name: attrs:
    {
      inherit name;
      # ULA /64 for this network, e.g. fd91:c924:a9ee:40::/64
      ula = "${ulaPrefix48}:${toString attrs.vlan}::/64";
      ulaGateway = "${ulaPrefix48}:${toString attrs.vlan}::1";
      # Subnet id used for GUA when a delegated prefix is present.
      ipv6SubnetId = subnetIdOf attrs.vlan;
      internet = false;
      gatewayOn = "arista";
      # Jumbo frames only where every member and the gateway agree on them.
      # Networks that meet greennet's trunk stay at 1500: raising one end
      # alone blackholes large packets (see modules/network/arista/_startup-config.nix).
      mtu = 1500;
    }
    // attrs;

  # The ULA a host with a `statics` entry is given on that network: the VLAN's
  # /64 with the IPv4 address's last octet as the interface id, read as text.
  # 10.40.0.20 becomes fd91:c924:a9ee:40::20, the same trick subnetIdOf plays
  # with the VLAN id, so the two addresses can be read off each other.
  ulaStaticOf =
    network: static:
    let
      octets = builtins.filter builtins.isString (builtins.split "\\." static.ipAddress);
    in
    "${ulaPrefix48}:${toString network.vlan}::${builtins.elemAt octets 3}";
in
rec {
  inherit
    ulaPrefix48
    delegatedPrefixLength
    subnetIdOf
    eui64
    ulaStaticOf
    ;
  ulaPrefix = "${ulaPrefix48}::/48";

  asn = {
    greennet = 65000;
    arista = 65001;
  };

  # Point-to-point transit between greennet and the Arista. A /31 (RFC 3021)
  # because it is a routed p2p link, not a broadcast segment.
  transit = {
    vlan = 20;
    ipv4 = "10.20.0.0/31";
    greennet = "10.20.0.0";
    arista = "10.20.0.1";
    ula = "${ulaPrefix48}:20::/64";
    ulaGreennet = "${ulaPrefix48}:20::1";
    # FRR needs a link-local on the peering interface to build the IPv6 BGP
    # next-hop. networkd would not reliably generate one on this interface --
    # it is the VLAN parent for the trunk -- and without it the v6 session
    # establishes then resets with "nexthop_set failed", exchanging nothing.
    # Declared explicitly so it does not depend on autogeneration or the MAC.
    linkLocalGreennet = "fe80::1/64";
    ulaArista = "${ulaPrefix48}:20::2";
    interface = "enp1s0f0"; # 10G ixgbe
  };

  wan.interface = "enp1s0f1"; # 10G ixgbe, cabled to the Fios ONT (links at 1G)

  # Backup WAN: Andrena wireless backhaul via the UniFi AP PoE injector on
  # enp4s0f1. Probed 2027-01-01: untagged 192.168.2.0/23 behind a shared
  # MikroTik (192.168.2.1), 600s DHCPv4 lease with no DNS option, IPv4-only
  # (no IPv6 RA/DHCPv6), full 1500 MTU, ~1-3 ms baseline with ~200-300 ms
  # wireless-mesh spikes.
  #
  # Speedtest 2027-01-01 (single-stream while Fios carried other traffic):
  # Cloudflare 14.6 Mbps down / 17.2 Mbps up, CacheFly ~12.3 Mbps down,
  # Hetzner 4.6 Mbps down; 4-stream parallel collapsed to 5.4 down / 4.7 up
  # from wireless-mesh contention and unshaped bufferbloat. Shape slightly
  # below the single-stream ceiling with CAKE so greennet owns the queue
  # instead of the MikroTik/AP shaper (router/failover.nix).
  wan.backupInterface = "enp4s0f1"; # 1G igb, backup WAN (Andrena)
  wan.backupBandwidth = {
    download = "12mbit";
    upload = "12mbit";
  };

  # Point-to-point WireGuard overlay between the herdr coding-agent VM and
  # greennet.
  # Deliberately outside 10.0.0.0/8 (following slzb-mr3u's 172.27.66.0/24) and
  # outside `networks`: this is an overlay tunnel, not a VLAN, so it must not
  # appear in localNetworks/isolatedNetworks/BGP/DNS ACLs.
  #
  # All internal agent access (greennet read-only SSH, agent-jump bastion to
  # rack hosts, and the NanoKVM MCP proxy) terminates on greennet over this
  # interface. greennet drops all forwarded traffic from it and disables
  # IPv4Forwarding on the interface, so agents never gain L3 reachability to
  # shamrock-mgmt, oob, power, swmgmt, or home.
  # The cloud VMs' public addresses, which is how anything reaches them (the
  # operator's ssh config, CI's deploys in modules/ci/effects.nix). Not in a
  # network: they are each their provider's.
  cloud = {
    helianthus-gcp-e2micro-000 = "35.185.104.28";
    helianthus-oci-e2-1micro-000 = "150.230.165.183";
    helianthus-oci-e2-1micro-001 = "150.136.173.117";
    helianthus-oci-a1flex4-24-000 = "129.213.99.148";
  };

  agentOverlay = {
    interface = "wg-herdr";
    ipv4 = "172.27.67.0/24";
    greennet = "172.27.67.1";
    listenPort = 51822;
    mcpProxyPort = 8090;
    greennetPublicKey = "inHIFzQrVUJL6lQLgjQTd7GclMOtOa1mUT0ayidps2c=";
    peers.herdr = {
      hostname = "herdr";
      ipAddress = "172.27.67.2";
      publicKey = "JF6aiyoK8q9n0DgFpEwcYCmMhXuCQzIvltHJsZ0lMWE=";
    };
  };

  # CI's WireGuard overlay to greennet (modules/aspects/services/wg-deploy.nix),
  # the agents' overlay's twin, kept apart from it so greennet can tell CI
  # from the agents: nixbot's deploys reach greennet (ssh as `deploy`) and,
  # through its `deploy-jump`, the NUT Pis behind its firewall. The hosts on
  # the cluster's networks (the nodes, dandelion0) nixbot reaches directly.
  # Same rules as wg-herdr: outside 10.0.0.0/8 and `networks`, terminated on
  # greennet, nothing forwarded.
  # The keys are null until the operator generates them (`wg genkey`); until
  # both are set, neither end brings the tunnel up.
  deployOverlay = {
    interface = "wg-deploy";
    ipv4 = "172.27.68.0/24";
    greennet = "172.27.68.1";
    listenPort = 51823;
    greennetPublicKey = "KSRONP0ZLK9+fqBodYSKdKE0yiP5HUjjL+iMvrTsOno=";
    peers.nixbot = {
      hostname = "nixbot";
      ipAddress = "172.27.68.2";
      publicKey = "RmssBM2J1xyUxR3CqlIR0kZOboQMJzuTXOQbuAwlUA8=";
    };
  };

  networks = {
    home = mkNetwork "home" {
      vlan = 10;
      description = "Home devices and APs. Untagged on its own physical port -- home gear is not VLAN aware.";
      ipv4 = "10.10.0.0/16";
      gateway = "10.10.0.1";
      gatewayOn = "greennet";
      # A bridge, not the physical port: the Home Assistant VM on greennet's
      # incus has to share this L2 segment with the devices it discovers, and
      # mDNS/SSDP/HomeKit do not survive being routed. Everything downstream
      # (networkd, Kea, the firewall) reads this key, so the whole estate
      # follows from the rename.
      interface = "br-home";
      uplinkInterface = "enp6s0"; # 1G r8169 -- the bridge's only port
      internet = true;
      # Where the /16 is spent. The third octet of a static says what kind of
      # thing it is, which is the whole point of having a /16 here.
      bands = {
        infrastructure = "10.10.0.0/24"; # APs, switches
        statics = "10.10.1.0/24"; # servers and services
        # Reserved leases for end devices, grouped by where the thing lives
        # rather than by what it does:
        #   .1-.9    hubs -- Home Assistant at .1
        #   .10-.49  smart home -- vacuums, TVs, streaming boxes, sensors
        #   .50-.99  office and lab -- printers, 3D printers, scanners
        # Conventions for reading a lease table, not subnets. The whole /24 is
        # one segment behind one gateway, so nothing enforces them; the split
        # exists because "is this the vacuum or the 3D printer" is the question
        # you actually ask of a lease list.
        devices = "10.10.2.0/24";
      };
      dhcp = {
        enable = true;
        # Everything outside the pool is reserved or static; see `bands` above
        # for how that space is divided.
        # Starts at .100.1 rather than .100.0: legal in a /16, but plenty of
        # software naively treats a trailing .0 as a network address.
        pool = {
          start = "10.10.100.1";
          end = "10.10.199.254";
        };
        reservations = [
          # The Home Assistant OS VM on greennet's incus. Its MAC is pinned on
          # the incus NIC device (modules/aspects/incus.nix) from this very
          # entry, which is what lets the lease be reserved before the VM has
          # ever booted. Last three octets of the MAC are the address in hex.
          {
            hostname = "home-assistant";
            hwAddress = "00:16:3e:0a:02:01";
            ipAddress = "10.10.2.1";
          }

          # SLZB-MR3U: Zigbee coordinator (CC2674P10) and Thread RCP
          # (EFR32MG24) on one ESP32-S3, running our own ESPHome firmware in
          # place of SLZB-OS. A hub, so it sits in the .1-.9 band beside the
          # thing it serves rather than out with the devices it coordinates.
          {
            hostname = "slzb-mr3u";
            hwAddress = "70:af:09:a5:0b:b7";
            ipAddress = "10.10.2.2";
          }

          # The smart-home devices themselves, from .10 up. Each MAC was
          # identified on the wire rather than read off a label, so the note
          # says how -- a bare OUI is not proof, and two of these have OUIs
          # registered to an ODM rather than to the brand on the box.

          # OUI 70:c9:32 is Dreame Technology, and it announces itself as
          # dreamevacuumr2492b.
          {
            hostname = "dreame-vacuum";
            hwAddress = "70:c9:32:8c:e8:c0";
            ipAddress = "10.10.2.10";
          }

          # Roku ECP on 8060 reports <friendlyName>55" TCL Roku TV</friendlyName>.
          {
            hostname = "roku-tv";
            hwAddress = "34:51:80:fa:9c:37";
            ipAddress = "10.10.2.11";
          }

          # Google Cast on 8009 and Android TV Remote on 6466/6467; its mDNS
          # TXT record carries md="onn. 4K Streaming Box". The OUI resolves to
          # Earda Technologies, which is the module vendor, not Walmart.
          {
            hostname = "onn-google-tv";
            hwAddress = "f0:96:02:0f:31:06";
            ipAddress = "10.10.2.12";
          }

          # Espressif OUI, announcing itself as transit-tracker-96e838.
          {
            hostname = "transit-tracker";
            hwAddress = "a4:cb:8f:96:e8:38";
            ipAddress = "10.10.2.13";
          }

          # Withings Body Smart
          {
            hostname = "body-smart-ee";
            hwAddress = "a4:7e:fa:36:5a:ee";
            ipAddress = "10.10.2.14";
          }

          # IKEA FÖRNUFTIG (ESPHome, ESP32-D0WDQ6 / ESP32 DEVKIT1)
          {
            hostname = "air-purifier-litterbox";
            hwAddress = "7c:9e:bd:48:a5:54";
            ipAddress = "10.10.2.15";
          }

          # SLWF-01 Pro v2.2 (Midea MAW12S1JWT-B Air Conditioner)
          {
            hostname = "air-conditioner-office";
            hwAddress = "d4:8c:49:34:f4:d8";
            ipAddress = "10.10.2.16";
          }

          # SLWF-01 Pro v2.2 (Midea Cube 20 MAD20S1QWT Dehumidifier)
          {
            hostname = "dehumidifier-office";
            hwAddress = "d4:8c:49:34:99:7d";
            ipAddress = "10.10.2.17";
          }

          # Cameras, from .30 up

          # ESP32-S3-CAM, Foyer
          {
            hostname = "camera-foyer";
            hwAddress = "b8:1f:3f:ab:c9:20";
            ipAddress = "10.10.2.30";
          }

          # ESP32-S3-CAM, Living Room
          {
            hostname = "camera-living-room";
            hwAddress = "b8:1f:3f:ab:14:80";
            ipAddress = "10.10.2.31";
          }

          # ESP32-S3-CAM, Bedroom
          {
            hostname = "camera-bedroom";
            hwAddress = "b8:1f:3f:ab:cc:64";
            ipAddress = "10.10.2.32";
          }

          # Office and lab, from .50 up. Same rule as above: identified on the
          # wire, and the note says how.

          # Serves UPnP as "EPSON_Linux ... Epson UPnP SDK", plus IPP on 631
          # and JetDirect on 9100. Paper, not filament.
          {
            hostname = "epson-printer";
            hwAddress = "38:1a:52:4b:b1:e1";
            ipAddress = "10.10.2.50";
          }

          # OUI 10:9c:70 is Prusa Research, and it announces itself as
          # prusa-mini.
          {
            hostname = "prusa-mini";
            hwAddress = "10:9c:70:08:1f:60";
            ipAddress = "10.10.2.51";
          }

          # The Centauri Carbon, running COSMOS OS -- which is Klipper
          # underneath, so it serves Mainsail over Moonraker and announces
          # itself as "cosmos.". Its OUI is FN-Link, the module vendor, with
          # nothing on it to suggest Elegoo.
          {
            hostname = "elegoo-centauri-carbon";
            hwAddress = "78:be:81:08:9f:a7";
            ipAddress = "10.10.2.52";
          }

          # nut-office's underlay: the RTL8152B in its OTG dongle, read from
          # /sys/class/net on the node itself (OUI 00:e0:4c is Realtek). Only
          # the WireGuard underlay -- NUT itself lives on shamrock-power -- but
          # a fixed address is what you SSH to when the tunnel is down.
          {
            hostname = "nut-office";
            hwAddress = "00:e0:4c:68:12:90";
            ipAddress = "10.10.2.53";
          }
        ];
      };
    };

    shamrock-internet = mkNetwork "shamrock-internet" {
      vlan = 30;
      description = "Shamrock workloads that are allowed to reach the internet.";
      ipv4 = "10.30.0.0/24";
      gateway = "10.30.0.1";
      internet = true;

      # Hosts with a fixed address here, from .10 up (.10-.19 for standalone
      # servers like dandelion0; .20-.29 for the hellebore cluster nodes so each
      # node keeps the same last octet across VLANs 30, 40, and 50). There is no
      # DHCP on this network -- the Arista is the gateway and Kea does not reach
      # across transit -- so each host configures its own address from this
      # entry. DNS and NTP are greennet's transit address, which bind and
      # chrony both listen on and which the firewall accepts from transit.
      statics = [
        # The rack's GPU node, on Arista Et33 (switches.arista.serverPorts).
        {
          hostname = "dandelion0";
          ipAddress = "10.30.0.10";
        }
        # Rack compute node 0, tagged on its X540 trunk (Arista Et17, panel
        # #7). Its 1G onboard NIC (Et1, panel #1) is a spare.
        {
          hostname = "hellebore0";
          ipAddress = "10.30.0.20";
        }
        # Rack compute node 1, tagged on its X540 trunk (Arista Et18, panel
        # #8). Its 1G onboard NIC (Et2, panel #2) is a spare.
        {
          hostname = "hellebore1";
          ipAddress = "10.30.0.21";
        }
        # Rack compute node 2, tagged on its X540 trunk (Arista Et19, panel
        # #9). Its 1G onboard NIC (Et3, panel #3) is a spare.
        {
          hostname = "hellebore2";
          ipAddress = "10.30.0.22";
        }
      ];
    };

    shamrock-cluster = mkNetwork "shamrock-cluster" {
      vlan = 40;
      description = "Kubernetes node-to-node traffic. No internet.";
      ipv4 = "10.40.0.0/24";
      gateway = "10.40.0.1";
      # Only servers and the Arista's SVI are on it; nothing here crosses
      # greennet's 1500-byte trunk.
      mtu = 9000;

      # Fixed host addresses matching each node's shamrock-internet octet.
      statics = [
        # Rack compute node 0, tagged on its X540 trunk (Arista Et17, panel #7).
        {
          hostname = "hellebore0";
          ipAddress = "10.40.0.20";
        }
        # Rack compute node 1, on its X540 trunk (Arista Et18, panel #8).
        {
          hostname = "hellebore1";
          ipAddress = "10.40.0.21";
        }
        # Rack compute node 2, on its X540 trunk (Arista Et19, panel #9).
        {
          hostname = "hellebore2";
          ipAddress = "10.40.0.22";
        }
      ];
    };

    shamrock-storage = mkNetwork "shamrock-storage" {
      vlan = 50;
      description = "Storage traffic. No internet.";
      ipv4 = "10.50.0.0/24";
      gateway = "10.50.0.1";
      # Ceph, on the hosts' own network (Rook host networking), benefits most.
      mtu = 9000;

      # Fixed host addresses matching each node's shamrock-internet octet.
      statics = [
        # The rack's GPU node, its 5GbE USB NIC on Arista Et52/1 (patch panel
        # #21). A CephFS client only (modules/aspects/services/cephfs-dandelion.nix),
        # at MTU 1500: the NIC's driver caps it there.
        {
          hostname = "dandelion0";
          ipAddress = "10.50.0.10";
        }
        # Rack compute node 0, 10G NIC on Arista Et20 (patch panel #10).
        {
          hostname = "hellebore0";
          ipAddress = "10.50.0.20";
        }
        # Rack compute node 1, 10G NIC on Arista Et21 (patch panel #11).
        {
          hostname = "hellebore1";
          ipAddress = "10.50.0.21";
        }
        # Rack compute node 2, 10G NIC on Arista Et22 (patch panel #12).
        {
          hostname = "hellebore2";
          ipAddress = "10.50.0.22";
        }
      ];
    };

    # Terminated on greennet, NOT behind the Arista. The switch's own
    # Management1 lives here, so putting the gateway on the switch would make
    # out-of-band management depend on the device being managed. Server BMCs
    # belong here too.
    # Management for BMCs, PDUs and the 10/100 kit on the rack's TL-SG1024DE.
    #
    # Rides the 10G trunk as a tagged VLAN, with greennet holding the gateway.
    # That is deliberate: the Arista only has to switch this VLAN at L2, so the
    # management network keeps working even when the switch's routing, BGP or
    # SVI config is broken -- which is when you most need to reach a BMC.
    shamrock-mgmt = mkNetwork "shamrock-mgmt" {
      vlan = 60;
      description = "Management: BMCs, PDUs, 10/100 kit. Tagged on the 10G trunk. No internet.";
      ipv4 = "10.60.0.0/24";
      gateway = "10.60.0.1";
      gatewayOn = "greennet";
      interface = "mgmt60"; # VLAN 60 on enp1s0f0
      parentInterface = "enp1s0f0";
      dhcp = {
        enable = true;
        pool = {
          start = "10.60.0.100";
          end = "10.60.0.199";
        };
        reservations = [
          # dandelion0's NanoKVM Full (Ethernet on TL-SG1024DE, VLAN 60).
          # Its USB gadget NIC on dandelion0 (48:da:35:6d:42:ce) stays unmanaged;
          # admin and MCP proxy access reach it strictly via shamrock-mgmt.
          {
            hostname = "nanokvm-dandelion0";
            hwAddress = "48:da:35:6f:42:ce";
            ipAddress = "10.60.0.20";
          }
          # hellebore0's NanoKVM PCIe (in the node, its own Ethernet onto
          # VLAN 60). Found 2026-11-20 on a pool lease (10.60.0.100) serving
          # the NanoKVM UI. Unlike dandelion0's, it redirects HTTP to HTTPS
          # with a self-signed CN=localhost cert.
          {
            hostname = "nanokvm-hellebore0";
            hwAddress = "48:da:35:6f:f7:4f";
            ipAddress = "10.60.0.21";
          }
          # hellebore1's NanoKVM PCIe, wired like hellebore0's. First seen
          # 2026-12-01 20:21 on a pool lease (10.60.0.100), when hellebore1
          # was plugged in. Its stock firmware had no /api/mcp (404); the
          # operator upgraded it the same evening. Redirects HTTP to HTTPS.
          {
            hostname = "nanokvm-hellebore1";
            hwAddress = "48:da:35:6f:06:e5";
            ipAddress = "10.60.0.22";
          }
          # hellebore2's NanoKVM PCIe, wired like hellebore0's. First seen
          # 2026-12-02 00:36 on a pool lease (10.60.0.100) after moving off
          # the TL-SG1024DE recovery port (24) onto VLAN 60. Redirects HTTP
          # to HTTPS.
          {
            hostname = "nanokvm-hellebore2";
            hwAddress = "48:da:35:6f:7c:e5";
            ipAddress = "10.60.0.23";
          }
        ];
      };
    };

    # UPS monitoring: the NUT servers, and nothing else.
    #
    # One subnet, reached two ways, both terminated on greennet. The Pis that
    # talk to the UPSes sit wherever the UPSes are, and upsd binds only to
    # their address here.
    #
    # VLAN 62, for nodes in the rack (`members`). They plug into the rack's
    # TL-SG1024DE -- the Arista's 10GBASE-T ports will not link at 100M, which
    # is all a Pi's OTG dongle does -- and the VLAN rides that switch's trunk to
    # the Arista and the Arista's to greennet, with no SVI on either: greennet
    # holds the gateway, so the segment carries only NUT nodes and anything
    # they send beyond it crosses greennet's forward chain. That chain accepts
    # nothing initiated from this network, which is what keeps a node off the
    # BMCs on shamrock-mgmt and off the servers -- sharing mgmt's VLAN would not.
    #
    # A WireGuard overlay, for nodes on a switch that cannot tag (`peers`) --
    # the office shelf. Each takes an ordinary home lease as its underlay and
    # dials in. That is the same trick as the SLZB-MR3U tunnel, for the same
    # reason: br-home is unfilterable (bridge-nf-call-iptables=0), so anything
    # listening on a home address is reachable by every home device. Bound
    # only in here, NUT is reachable solely by routing through greennet.
    #
    # On greennet the VLAN owns the /24; wg-power carries only a /32 plus the
    # per-peer /32 routes WireGuard installs, which win on length. The one
    # cost is that a VLAN node cannot reach an overlay node (it would ARP for
    # it on-link). Nothing needs to: NUT nodes only ever talk to their clients.
    #
    # Who may reach upsd (tcp/3493) is router/firewall.nix: Home Assistant,
    # and the Arista's server networks for their upsmon secondaries.
    #
    # IPv4 only. Nothing needs v6 to reach a UPS, and the firewall rules are
    # written against v4 addresses.
    shamrock-power = mkNetwork "shamrock-power" {
      vlan = 62;
      description = "UPS monitoring (NUT). VLAN plus WireGuard overlay, both terminated on greennet. No internet.";
      ipv4 = "10.62.0.0/24";
      gateway = "10.62.0.1";
      gatewayOn = "greennet";
      interface = "wg-power";
      vlanInterface = "power62"; # VLAN 62 on enp1s0f0
      parentInterface = "enp1s0f0";
      listenPort = 51821;

      # greennet's half of the tunnel. Its private key is in
      # secrets/hosts/greennet.yaml; nodes carry this public half inline.
      # null until generated -- nodes refuse to evaluate without it.
      greennetPublicKey = "9LKc3EDztJMpXr1S2JwMwRus9stx7cUpXb25FfY0yjg=";

      # One entry per NUT node, from .10 up. `publicKey` is the node's
      # WireGuard public key; its private half is in
      # secrets/hosts/<hostname>.yaml. A peer with a null key is skipped on
      # greennet, so an entry can land before its node has been imaged.
      peers = [
        # Pi Zero 2 W on the office network shelf, USB to a CyberPower SL750U.
        {
          hostname = "nut-office";
          ipAddress = "10.62.0.10";
          publicKey = "A347CEaXzysf62ytaii3XXDLAaFWdNnRCXvJCQn58E4=";
        }
      ];

      # NUT nodes on VLAN 62, numbered on from the peers. Static addresses,
      # so no DHCP scope and no MACs to collect. `switchPort` is the
      # TL-SG1024DE port (switches.easysmart) that modules/network/easysmart/_config.nix puts
      # in this VLAN.
      members = [
        # Pi Zero 2 W in the server rack, USB to a Tripp Lite SMART2200RM2U.
        {
          hostname = "nut-rack-2200";
          ipAddress = "10.62.0.11";
          switchPort = 3;
        }
        # Pi Zero 2 W in the server rack, USB to a Tripp Lite SMART1500RM2U.
        {
          hostname = "nut-rack-1500";
          ipAddress = "10.62.0.12";
          switchPort = 2;
        }
      ];
    };

    # The TL-SG1024DE's own management plane, and nothing else.
    #
    # It is an Easy Smart switch: a plain-HTTP web UI and a UDP config
    # protocol, run by the switch chip's little MCU. Neither is something to
    # leave on a network other devices share, so it gets this /29 with
    # greennet as the only other host. greennet's firewall names this
    # interface in no rule at all, so the policy drops cover it both ways, and
    # greennet itself -- an ssh forward, for easysmart-deploy or a browser --
    # is the one thing that can reach the switch.
    #
    # Untagged between the Arista (Et47, native VLAN) and the switch's port 1,
    # because the switch's CPU answers only untagged frames. Tagged on the 10G
    # trunk to greennet like the rest. No SVI on the Arista.
    #
    # The limit, which nothing on stock firmware fixes: there is no management
    # VLAN setting, and the CPU reportedly answers untagged frames arriving on
    # *any* port. A device plugged into this switch that deliberately puts
    # itself in this /29 can still reach the UI. What this network buys is
    # that nothing routed can, and that the password never crosses VLAN 60 or
    # 62.
    shamrock-swmgmt = mkNetwork "shamrock-swmgmt" {
      vlan = 63;
      description = "TL-SG1024DE management only. Reached from greennet itself. No internet.";
      ipv4 = "10.63.0.0/29";
      gateway = "10.63.0.1";
      gatewayOn = "greennet";
      interface = "swmgmt63"; # VLAN 63 on enp1s0f0
      parentInterface = "enp1s0f0";
    };

    # Dedicated point-to-point link between greennet and the Arista's
    # Management1. This is the only genuinely out-of-band path: Management1 is
    # CPU-attached on the switch, so it bypasses the switching ASIC entirely,
    # and this cable reaches greennet without crossing anything else.
    #
    # Its own subnet rather than part of shamrock-mgmt, because it is a separate
    # L2 segment -- bridging the two on greennet would hand the OOB link the
    # same failure domain it exists to avoid.
    #
    # A /29 rather than a /31: ZTP needs a DHCP pool to bootstrap from.
    shamrock-oob = mkNetwork "shamrock-oob" {
      vlan = 61;
      description = "Out-of-band: greennet <-> Arista Management1, point to point.";
      ipv4 = "10.61.0.0/29";
      gateway = "10.61.0.1";
      gatewayOn = "greennet";
      interface = "enp4s0f0"; # 1G igb, dedicated to the switch
      dhcp = {
        enable = true;
        # Only used during ZTP; the config the switch downloads pins it to
        # its static address.
        pool = {
          start = "10.61.0.3";
          end = "10.61.0.6";
        };
        reservations = [ ];
      };
    };
  };

  # The Arista is described here rather than in its own config so the switch,
  # greennet's BGP prefix-lists and the firewall all read the same numbers.
  switches.arista = {
    hostname = "arista-7050tx";
    model = "DCS-7050TX-64-R"; # 48x 10GBASE-T (Et1-48) + 4x QSFP+ (Et49-52)
    eosVersion = "4.28.11M";
    asn = 65001;

    # Physical roles, as cabled.
    #
    # Ethernet48 is a trunk rather than a routed port so the management VLAN
    # can ride the same 10G run as the transit link -- greennet is in another
    # room and there are only two cables between them.
    uplinkPort = "Ethernet48"; # trunk to greennet enp1s0f0 (10G)
    # Ethernet47, the trunk to the TL-SG1024DE, is switches.easysmart.aristaPort.

    # Servers cabled straight to a 10GBASE-T port. `mode = "access"` puts the
    # port untagged in `vlan`; `mode = "trunk"` carries `vlans` tagged, with
    # untagged frames dropped (`native vlan tag`).
    #
    # The hellebore nodes trunk shamrock-internet and shamrock-cluster onto
    # one X540 port rather than putting internet on the 1G onboard NIC: the
    # 10G trunk to greennet (and a faster Fios plan) would otherwise be
    # capped at 1G for everything the cluster serves or fetches. Both VLANs
    # are tagged, none native, because a VLAN's MTU cannot exceed its
    # parent's: cluster needs a 9000-byte parent, and an untagged internet
    # VLAN on that parent would then send 9000-byte frames onto a 1500-byte
    # network. The 1G onboard ports are left as spares, still in VLAN 30.
    #
    # No per-port MTU: EOS switchports already forward frames up to 9214
    # bytes. Only the routed SVIs need raising, from each network's `mtu`.
    serverPorts = [
      # hellebore0: X540 port 1 (top) trunks internet + cluster (patch panel
      # #7), X540 port 0 (bottom) is storage (#10). The 1G onboard (#1) is a
      # spare.
      {
        port = "Ethernet1";
        host = "hellebore0";
        description = "hellebore0 :: spare (1G onboard, unconfigured on the host)";
        mode = "access";
        vlan = 30;
      }
      {
        port = "Ethernet17";
        host = "hellebore0";
        description = "hellebore0 :: shamrock-internet + shamrock-cluster";
        mode = "trunk";
        vlans = [
          30
          40
        ];
      }
      {
        port = "Ethernet20";
        host = "hellebore0";
        description = "hellebore0 :: shamrock-storage";
        mode = "access";
        vlan = 50;
      }
      # hellebore1: the same as hellebore0, one port along. Confirmed by LLDP
      # from the live ISO on 2026-12-01: X540 port 1 sees Et18, port 0 sees
      # Et21, the onboard 1G sees Et2.
      {
        port = "Ethernet2";
        host = "hellebore1";
        description = "hellebore1 :: spare (1G onboard, unconfigured on the host)";
        mode = "access";
        vlan = 30;
      }
      {
        port = "Ethernet18";
        host = "hellebore1";
        description = "hellebore1 :: shamrock-internet + shamrock-cluster";
        mode = "trunk";
        vlans = [
          30
          40
        ];
      }
      {
        port = "Ethernet21";
        host = "hellebore1";
        description = "hellebore1 :: shamrock-storage";
        mode = "access";
        vlan = 50;
      }
      # hellebore2: the same again, one more port along. Confirmed by LLDP
      # from the live ISO on 2026-12-02: X540 port 1 sees Et19, port 0 sees
      # Et22, the onboard 1G sees Et3.
      {
        port = "Ethernet3";
        host = "hellebore2";
        description = "hellebore2 :: spare (1G onboard, unconfigured on the host)";
        mode = "access";
        vlan = 30;
      }
      {
        port = "Ethernet19";
        host = "hellebore2";
        description = "hellebore2 :: shamrock-internet + shamrock-cluster";
        mode = "trunk";
        vlans = [
          30
          40
        ];
      }
      {
        port = "Ethernet22";
        host = "hellebore2";
        description = "hellebore2 :: shamrock-storage";
        mode = "access";
        vlan = 50;
      }
      # dandelion0's motherboard NIC, on shamrock-internet. Its address is
      # the `statics` entry there.
      {
        port = "Ethernet33";
        host = "dandelion0";
        mode = "access";
        vlan = 30;
      }
      # dandelion0's 5GbE USB NIC, on shamrock-storage for its CephFS mount.
      # The bottom-right QSFP+ (patch panel #21), through a QSA and a
      # 10GBASE-T SFP+. EOS sees only a 10G port; the SFP+ rate-adapts its
      # copper side down to the NIC's 5G and buffers the difference, which
      # needs the switch to honour PAUSE. Without flowcontrol receive, the
      # first sustained CephFS write (2026-12-02) got 94 pause frames
      # ignored (EOS logs FLOWCONTROL-4-PAUSE_FRAME_RECEIVED), heavy loss,
      # and then nothing at all reaching dandelion0 while the switch kept
      # sending. If honouring PAUSE is not enough, egress `shape rate` on
      # the port (~4.5G) is the fallback.
      {
        port = "Ethernet52/1";
        host = "dandelion0";
        description = "dandelion0 :: shamrock-storage (5GbE USB)";
        mode = "access";
        vlan = 50;
        flowcontrolReceive = true;
      }
    ];

    # Transit lives on the trunk's native VLAN, so it needs an SVI rather than
    # a routed interface. This is the BGP peering address.
    transitVlan = 20;
    transitIpv4 = "10.20.0.1";
    transitUla = "${ulaPrefix48}:20::2";

    # Management1: the real out-of-band path. CPU-attached, so it keeps working
    # when the switching ASIC does not, and it has its own cable to greennet.
    # This is also where ZTP bootstraps from.
    oobIpv4 = "10.61.0.2";
    oobUla = "${ulaPrefix48}:61::2";
    oobPrefixLength = 29;

    # Stock fans were replaced with lower-RPM ones. They appear not to respond
    # to PWM at all -- EOS commanding 72% and 100% both measured 37-38% actual,
    # i.e. they simply run flat out -- so 38% is their full output expressed
    # against the stock fans max RPM.
    #
    # EOS marks a fan Failed when commanded and measured speed diverge too far.
    # Commanding 100 therefore put all four chassis fans into Failed, giving
    # "Insufficient fans", and the switch shut itself down (overheat action is
    # shutdown). Auto is no better long term: it ramps under load and hits the
    # same divergence.
    #
    # Pinning the command to what the fans actually deliver keeps EOS health
    # checks satisfied while changing nothing physical -- the fans were already
    # at maximum either way.
    #
    # Range is 30-100. `environment fan-speed auto` returns to the stock curve.
    fanSpeedPercent = 38;

    # How long a `commit timer` apply waits for confirmation before reverting
    # itself. This is the only thing between a bad config and a walk to the
    # console, so it lives in data rather than buried in the deploy script.
    commitTimer = "00:05:00";

    # ZTP: DHCP option 67 points the switch here. Served by nginx on the OOB
    # link, because that is the interface that has a DHCP pool during ZTP.
    ztpUrl = "http://10.61.0.1/ztp/startup-config";
  };

  # The rack's gigabit edge switch: everything that cannot link at 1G/10G on
  # the Arista -- the 10/100 management kit, and the NUT Pis -- hangs off it.
  # A TP-Link Easy Smart switch, configured by modules/network/easysmart/_deploy.nix from
  # what is here; see shamrock-swmgmt above for why its management is fenced
  # off.
  switches.easysmart = {
    hostname = "tl-sg1024de";
    model = "TL-SG1024DE";
    hardwareVersion = "6.0";
    firmware = "1.0.0 Build 20230220 Rel.32372";
    portCount = 24;

    uplinkPort = 1; # trunk to the Arista
    aristaPort = "Ethernet47";

    # Untagged in shamrock-swmgmt and normally empty: plug a laptop in here
    # (10.63.0.3/29) to reach the UI when the path through greennet is broken.
    recoveryPort = 24;

    # Static, set by hand in the UI: easysmart-deploy never writes it, since
    # changing it cuts the deploy's own path. It only checks it.
    mgmtIpv4 = "10.63.0.2";
    mgmtNetmask = "255.255.255.248";

    # The VLAN carried untagged between aristaPort and uplinkPort, read by both
    # the Arista and the Easy Smart config generators so the two ends cannot
    # disagree. 60 while the switch is being moved onto shamrock-swmgmt -- its
    # management is still on its mgmt lease then -- and 63 once it is.
    uplinkNativeVlan = 63;

    # VLAN names are cut off at 10 bytes by the web UI.
    vlanNames = {
      "60" = "mgmt";
      "62" = "power";
      "63" = "swmgmt";
    };
  };

  # Kubernetes clusters. Each node is a server with `statics` on the three
  # networks named here; the node list is the cluster's membership, read by
  # the kubernetes aspect (etcd's initial cluster, the API certificate's
  # names), the Arista (BGP listen ranges) and greennet (prefix filters).
  #
  # Address families: dual-stack, IPv4 primary. IPv6 is ULA throughout,
  # carved from subnet ids above 0x99 so no VLAN's /64 can collide, and
  # mirroring the IPv4 numbers (10.244 -> :244::). Pods reach the IPv6
  # internet through NAT66 on greennet (router/firewall.nix), since the
  # Arista's networks have no GUA.
  #
  # Only load balancers and the API server's ClusterIP leave the cluster, as
  # /32 and /128 routes over BGP from every node to the Arista (and on to
  # greennet). Pod and service ranges are never announced: pods are
  # masqueraded to their node's address when leaving the cluster.
  kubernetes.clusters.hellebore = rec {
    name = "hellebore";
    asn = 65010;
    domain = "cluster.local";

    # Every member runs the control plane, etcd and workloads alike.
    nodes = [
      "hellebore0"
      "hellebore1"
      "hellebore2"
    ];

    # Which network each role uses. `node` carries the kubelet's InternalIP,
    # etcd and pod-to-pod traffic (10G, jumbo). `service` carries the default
    # route, BGP to the Arista, load-balancer ingress and pod egress.
    # `storage` is Ceph's public and cluster network (Rook host networking).
    networks = {
      node = "shamrock-cluster";
      service = "shamrock-internet";
      storage = "shamrock-storage";
    };

    # What each node names its interface on each of those networks. Fixed
    # across the cluster because Cilium's device list is cluster-wide; hosts
    # create them under these names (see modules/aspects/hellebore-node.nix).
    interfaces = {
      node = "cluster40";
      service = "internet30";
      storage = "storage50";
    };

    # The API server. On a node, everything reaches its own local API server
    # through `localName` (an /etc/hosts entry for 127.0.0.1 and ::1), so
    # nothing in the bootstrap path depends on DNS, BGP or Cilium. Off the
    # cluster, `name` resolves to the `kubernetes` Service's ClusterIP, which
    # Cilium announces over BGP; it is IPv4 only because the apiserver gives
    # that Service a single family (the primary one).
    api = {
      name = "api.${name}.lan.shamrock.systems";
      localName = "k8s-api.localhost";
      port = 6443;
      clusterIp = "10.245.0.1"; # always the first address of services.ipv4
    };

    pods = {
      ipv4 = "10.244.0.0/16";
      ipv4NodeMaskSize = 24;
      # The whole /64 is reserved and routed natively; Cilium allocates from
      # a /96 of it, because its per-node allocator handles at most 16 bits of
      # node index (a /96 split into /112s).
      ipv6 = "fd91:c924:a9ee:244::/64";
      ipv6Pool = "fd91:c924:a9ee:244::/96";
      ipv6NodeMaskSize = 112;
    };

    services = {
      ipv4 = "10.245.0.0/16";
      # /108 is the largest IPv6 service range the apiserver accepts.
      ipv6 = "fd91:c924:a9ee:245::/108";
      dnsIpv4 = "10.245.0.10";
      dnsIpv6 = "fd91:c924:a9ee:245::a";
    };

    loadBalancers = {
      ipv4 = "10.246.0.0/24";
      ipv6 = "fd91:c924:a9ee:246::/112";

      # Fixed addresses for Services that a DNS name points at, requested
      # with Cilium's lbipam.cilium.io/ips. Everything else takes the next
      # free address from the bottom of the pool, so fixed ones sit at .10
      # and up, where nothing dynamic reaches while the cluster has fewer
      # than ten load balancers. The IPv6 address reuses the IPv4 last octet
      # as text (.10 -> ::10), as ulaStaticOf does.
      addresses = {
        # The `shamrock` Ceph object store (RGW), at `name` from inside and
        # out: greennet's RPZ answers it with this address, and publicly it is
        # the cluster's Cloudflare tunnel. One label under the zone, which is
        # what Cloudflare's Universal SSL covers. A second cluster with an
        # object store needs a different name.
        # (modules/kubernetes/apps/rook-ceph.nix).
        s3 = {
          name = "s3.shamrock.systems";
          ipv4 = "10.246.0.10";
          ipv6 = "fd91:c924:a9ee:246::10";
        };
        # The Istio ingress Gateway (modules/kubernetes/apps/istio.nix). Public
        # names reach it through the cluster's tunnel, by its Service, not
        # this address (modules/kubernetes/apps/cloudflared.nix); this is
        # for reaching it from inside.
        ingress = {
          ipv4 = "10.246.0.11";
          ipv6 = "fd91:c924:a9ee:246::11";
        };
        # The attic binary cache the nodes substitute day-2 Nix images from
        # (modules/kubernetes/apps/nix-cache.nix). By address, not name, so
        # greennet needs no record.
        cache = {
          ipv4 = "10.246.0.12";
          ipv6 = "fd91:c924:a9ee:246::12";
        };
        # herdr, the coding-agent VM (modules/hosts/herdr/): its ssh, which
        # herdr-desktop and `hc` connect to. Named herdr.lan.shamrock.systems
        # by greennet; reached from home and over WARP.
        herdr = {
          name = "herdr.lan.shamrock.systems";
          ipv4 = "10.246.0.13";
          ipv6 = "fd91:c924:a9ee:246::13";
        };
        # OpenBao, the secrets and identity service
        # (modules/kubernetes/apps/openbao.nix): its active server, by this
        # name, which greennet serves and its Let's Encrypt certificate
        # carries. Internal only: from home, WARP and the cluster.
        openbao = {
          name = "bao.lan.shamrock.systems";
          ipv4 = "10.246.0.14";
          ipv6 = "fd91:c924:a9ee:246::14";
        };
        # The write-only telemetry ingest endpoint (VMAuth in
        # modules/kubernetes/apps/victoria-metrics.nix): metrics and journals
        # from the managed hosts. Hosts push to this address, not the name,
        # so pushing never depends on DNS; greennet serves the name anyway.
        # Internal only: the CiliumNetworkPolicy on the VMAuth pods admits
        # the hosts listed there and drops everyone else.
        ingest = {
          name = "ingest.lan.shamrock.systems";
          ipv4 = "10.246.0.15";
          ipv6 = "fd91:c924:a9ee:246::15";
        };
      };
    };

    # Pod MTU. Pods egress to the internet through the 1500-byte service
    # network, so they stay at 1500 even though the node network is jumbo.
    podMtu = 1500;

    # Where the Arista accepts BGP sessions from: the .20-.29 hellebore block
    # on the service network (ulaStaticOf maps .2x to ::2x).
    bgpListen = {
      ipv4 = "10.30.0.16/28";
      ipv6 = "fd91:c924:a9ee:30::20/124";
    };

    # What the cluster may announce, as prefix-list matches that read the same
    # in EOS and FRR. The Arista accepts these from the nodes and passes them
    # to greennet, which accepts them from the Arista.
    announcedIpv4 = [
      "${loadBalancers.ipv4} ge 32"
      "${api.clusterIp}/32"
    ];
    announcedIpv6 = [ "${loadBalancers.ipv6} ge 128" ];
  };

  # The cluster a host belongs to, or null.
  kubernetesClusterOf =
    hostname:
    let
      matches = builtins.filter (c: builtins.elem hostname c.nodes) (
        builtins.attrValues kubernetes.clusters
      );
    in
    if matches == [ ] then null else builtins.head matches;

  # What an enrolled WARP device may reach through greennet's Cloudflare
  # tunnel (modules/aspects/services/greennet-tunnel.nix). Each target becomes
  # a tunnel route and a split-tunnel include at Cloudflare, and an allow rule
  # in the connector's own output chain on greennet (router/firewall.nix),
  # which is what actually enforces the ports: Cloudflare will carry anything
  # to a routed address. `tcp`/`udp` null means every port.
  #
  # greennet is reached on its transit address, not its home one: 10.20.0.0
  # is unlikely to collide with whatever network a remote client is on, and
  # it answers from home too (home may reach greennet's every address).
  # Its DNS is the resolver WARP clients use for the lan.* zones (local
  # domain fallback), so internal names work away from home.
  warp.targets =
    let
      ha = reservationByName networks.home "home-assistant";
    in
    [
      {
        name = "shamrock-internet";
        description = "shamrock-internet (dandelion0, hellebore*) via greennet";
        ipv4 = networks.shamrock-internet.ipv4;
        tcp = null;
        udp = null;
      }
      {
        name = "greennet";
        description = "greennet itself: ssh and lan.* DNS";
        ipv4 = "${transit.greennet}/32";
        tcp = [
          22
          53
        ];
        udp = [ 53 ];
      }
      {
        name = "home-assistant";
        description = "Home Assistant (https://ha.lan.greencappuccino.net)";
        ipv4 = "${ha.ipAddress}/32";
        tcp = [
          443
          8123
        ];
        udp = [ ];
      }
    ]
    ++ builtins.concatMap (c: [
      {
        name = "${c.name}-api";
        description = "${c.name} Kubernetes API (${c.api.name})";
        ipv4 = "${c.api.clusterIp}/32";
        tcp = [ 443 ];
        udp = [ ];
      }
      {
        name = "${c.name}-load-balancers";
        description = "${c.name} Kubernetes load balancers";
        ipv4 = c.loadBalancers.ipv4;
        tcp = null;
        udp = null;
      }
    ]) (builtins.attrValues kubernetes.clusters);

  # The zones WARP clients resolve through greennet rather than locally.
  warp.dnsZones = [
    "lan.shamrock.systems"
    "lan.greencappuccino.net"
  ];

  # --- Derived views, so consumers do not re-implement these filters ---

  # Networks greennet itself terminates (has an interface and an address in).
  localNetworks = builtins.filter (n: n.gatewayOn == "greennet") (builtins.attrValues networks);

  # Networks reachable via BGP through the Arista.
  routedNetworks = builtins.filter (n: n.gatewayOn == "arista") (builtins.attrValues networks);

  # Networks permitted to egress to the internet (masqueraded / forwarded to WAN).
  internetNetworks = builtins.filter (n: n.internet) (builtins.attrValues networks);

  # Networks that must never reach the internet. This list is what the firewall
  # enforces; "no internet" is a property of the ruleset, not of the routing.
  isolatedNetworks = builtins.filter (n: !n.internet) (builtins.attrValues networks);

  # A reservation looked up by hostname, so consumers that must agree with a
  # lease -- greennet's incus profile pins the same MAC the VM's reservation
  # names -- read it from here instead of re-filtering the list. Throws rather
  # than returning null: a silent miss would hand the instance a random MAC and
  # a dynamic address, which is exactly the failure this indirection prevents.
  reservationByName =
    network: hostname:
    let
      matches = builtins.filter (r: r.hostname == hostname) network.dhcp.reservations;
    in
    if matches == [ ] then
      throw "ipam: no reservation named '${hostname}' in network '${network.name}'"
    else
      builtins.head matches;

  # The same lookup for a node on shamrock-power, whose membership is a
  # `members` (VLAN) or `peers` (WireGuard) entry rather than a lease. The
  # result says which, as `attachment`.
  nodeByName =
    network: hostname:
    let
      tag = attachment: map (n: n // { inherit attachment; });
      matches = builtins.filter (n: n.hostname == hostname) (
        tag "vlan" network.members ++ tag "wireguard" network.peers
      );
    in
    if matches == [ ] then
      throw "ipam: no node named '${hostname}' in network '${network.name}'"
    else
      builtins.head matches;

  # The same lookup for a host with a fixed address on a network without
  # DHCP (`statics`). Throws for the same reason: a miss would leave the host
  # configuring no address at all.
  staticByName =
    network: hostname:
    let
      matches = builtins.filter (s: s.hostname == hostname) (network.statics or [ ]);
    in
    if matches == [ ] then
      throw "ipam: no static named '${hostname}' in network '${network.name}'"
    else
      builtins.head matches;

  # The ULA a reserved host forms on its network, derived from the very MAC
  # its lease is keyed on. This is what internal AAAA records point at: unlike
  # the GUA, it survives Fios renumbering the delegated prefix.
  #
  #   ipam.ulaOf ipam.networks.home (ipam.reservationByName ipam.networks.home "home-assistant")
  ulaOf = network: reservation: eui64 "${ulaPrefix48}:${toString network.vlan}" reservation.hwAddress;

  allIpv4 = map (n: n.ipv4) (builtins.attrValues networks);
  allUla = map (n: n.ula) (builtins.attrValues networks);
}
