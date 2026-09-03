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

    shamrock-mgmt = mkNetwork "shamrock-mgmt" {
      vlan = 60;
      description = "Out-of-band and management interfaces. No direct internet.";
      ipv4 = "10.60.0.0/24";
      gateway = "10.60.0.1";
    };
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
