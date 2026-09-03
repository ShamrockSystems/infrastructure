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
# VLANs 70-250 are unallocated -- guest, IoT, cameras, lab.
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
    }
    // attrs;
in
rec {
  inherit ulaPrefix48 delegatedPrefixLength subnetIdOf;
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

  networks = {
    home = mkNetwork "home" {
      vlan = 10;
      description = "Home devices and APs. Untagged on its own physical port -- home gear is not VLAN aware.";
      ipv4 = "10.10.0.0/16";
      gateway = "10.10.0.1";
      gatewayOn = "greennet";
      interface = "enp6s0"; # 1G r8169
      internet = true;
      dhcp = {
        enable = true;
        # .0.x infrastructure (APs, switches), .1-.9 statics/reservations,
        # .100-.199 dynamic pool.
        # Starts at .100.1 rather than .100.0: legal in a /16, but plenty of
        # software naively treats a trailing .0 as a network address.
        pool = {
          start = "10.10.100.1";
          end = "10.10.199.254";
        };
        reservations = [
          # { hostname = "ap-living-room"; hwAddress = "..."; ipAddress = "10.10.0.10"; }
        ];
      };
    };

    shamrock-internet = mkNetwork "shamrock-internet" {
      vlan = 30;
      description = "Shamrock workloads that are allowed to reach the internet.";
      ipv4 = "10.30.0.0/24";
      gateway = "10.30.0.1";
      internet = true;
    };

    shamrock-cluster = mkNetwork "shamrock-cluster" {
      vlan = 40;
      description = "Kubernetes node-to-node traffic. No internet.";
      ipv4 = "10.40.0.0/24";
      gateway = "10.40.0.1";
    };

    shamrock-storage = mkNetwork "shamrock-storage" {
      vlan = 50;
      description = "Storage traffic. No internet.";
      ipv4 = "10.50.0.0/24";
      gateway = "10.50.0.1";
    };

    # Terminated on greennet, NOT behind the Arista. The switch's own
    # Management1 lives here, so putting the gateway on the switch would make
    # out-of-band management depend on the device being managed. Server BMCs
    # belong here too.
    # Management for BMCs, PDUs and the 10/100 kit behind the unmanaged switch.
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
        reservations = [ ];
      };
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
    mgmtAccessPort = "Ethernet47"; # VLAN 60 access, to the unmanaged 10/100 switch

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

  allIpv4 = map (n: n.ipv4) (builtins.attrValues networks);
  allUla = map (n: n.ula) (builtins.attrValues networks);
}
