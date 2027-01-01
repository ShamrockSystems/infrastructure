# greennet's dataplane: systemd-networkd replacing NetworkManager.
#
# Interfaces come from the IPAM file rather than being spelled out here, so the
# address plan has exactly one home.
#
# Only `gatewayOn = "greennet"` networks become interfaces. The shamrock VLANs
# are the Arista's job -- greennet reaches them as BGP routes over the transit
# /31, and has no address in them at all.
{ ipam, ... }:
{
  den.aspects.router-networkd.nixos =
    { lib, ... }:
    let
      home = ipam.networks.home;
      mgmt = ipam.networks.shamrock-mgmt;
      oob = ipam.networks.shamrock-oob;
      swmgmt = ipam.networks.shamrock-swmgmt;
      prefixLenOf = cidr: lib.toInt (lib.last (lib.splitString "/" cidr));
      homePrefixLen = prefixLenOf home.ipv4;
      mgmtPrefixLen = prefixLenOf mgmt.ipv4;
      oobPrefixLen = prefixLenOf oob.ipv4;
    in
    {
      networking.useNetworkd = true;
      networking.useDHCP = false;
      networking.networkmanager.enable = lib.mkForce false;

      # Predictable names are already in use (enp*); make it explicit that we
      # depend on them, since the IPAM file names interfaces directly.
      networking.usePredictableInterfaceNames = true;

      boot.kernel.sysctl = {
        "net.ipv4.conf.all.forwarding" = true;
        "net.ipv6.conf.all.forwarding" = true;
        # We are the router: never accept RA-installed default routes on LAN
        # sides, and only accept them on WAN (set per-interface below).
        "net.ipv6.conf.all.accept_ra" = 0;
        # Reverse-path filtering in loose mode -- strict breaks asymmetric
        # paths once BGP is in play.
        "net.ipv4.conf.all.rp_filter" = 2;
        "net.ipv4.conf.default.rp_filter" = 2;

        # Home is a bridge (see below) and the incus aspect loads br_netfilter,
        # which by default pushes *bridged* frames through the ip/ip6 netfilter
        # hooks -- i.e. through our inet forward chain, whose policy is drop.
        # That would blackhole every device-to-device conversation on the home
        # segment, the VM included, while the router itself kept working.
        # Bridging is L2; it has no business in the L3 filter.
        #
        # systemd-sysctl runs after systemd-modules-load, so these keys exist
        # by the time they are written.
        "net.bridge.bridge-nf-call-iptables" = 0;
        "net.bridge.bridge-nf-call-ip6tables" = 0;
        "net.bridge.bridge-nf-call-arptables" = 0;
      };

      systemd.network.enable = true;

      # --- WAN: Fios ONT ---------------------------------------------------
      systemd.network.networks."10-wan" = {
        matchConfig.Name = ipam.wan.interface;
        networkConfig = {
          # ipv6 too: the delegated prefix arrives over DHCPv6, not SLAAC.
          DHCP = "yes";
          # Fios hands out IPv6 by prefix delegation, not SLAAC, so we accept
          # RA (for the default route) but take addressing from DHCPv6-PD.
          IPv6AcceptRA = true;
          LinkLocalAddressing = "ipv6";
          # This is the edge: do not trust anything downstream-ish here.
          IPMasquerade = "no";
          IPv4Forwarding = true;
          IPv6Forwarding = true;
        };
        dhcpV4Config = {
          UseDNS = true;
          UseRoutes = true;
          RouteMetric = 1024;
          # Fios binds the lease to this NIC's MAC; keep the client stable.
          ClientIdentifier = "mac";
        };
        dhcpV6Config = {
          # Ask for a /56 explicitly -- 256 /64s, one per VLAN id. Fios already
          # delegates one without the hint, but asking makes the size a
          # property of this config rather than of their defaults.
          PrefixDelegationHint = "::/56";
          UseDNS = true;
        };
        ipv6AcceptRAConfig.UseDNS = true;
        linkConfig.RequiredForOnline = "routable";
      };

      # --- Home LAN: a bridge over its own untagged port --------------------
      # The addresses live on the bridge rather than on enp6s0 so that virtual
      # machines on greennet's incus can join this segment directly. Home
      # Assistant has to: mDNS, SSDP, HomeKit and Matter are all link-local
      # multicast, and none of it survives being routed.
      systemd.network.netdevs."15-home-bridge" = {
        netdevConfig = {
          Name = home.interface;
          Kind = "bridge";
        };
        # One port, and no path to a second switch, so there is no loop to
        # break -- STP would only buy a forwarding delay on every link event.
        bridgeConfig.STP = false;
      };

      # The physical port: enslaved, and deliberately address-less. Anything
      # configured here instead of on the bridge would be invisible to the VMs.
      systemd.network.networks."16-home-uplink" = {
        matchConfig.Name = home.uplinkInterface;
        networkConfig = {
          Bridge = home.interface;
          LinkLocalAddressing = "no";
          IPv6AcceptRA = false;
        };
        linkConfig.RequiredForOnline = "no";
      };

      # --- Home LAN addressing, on the bridge -------------------------------
      systemd.network.networks."20-home" = {
        matchConfig.Name = home.interface;
        address = [
          "${home.gateway}/${toString homePrefixLen}"
          "${home.ulaGateway}/64"
        ];
        networkConfig = {
          # We are the gateway here; never take a default route from a client.
          IPv6AcceptRA = false;
          LinkLocalAddressing = "ipv6";
          IPv4Forwarding = true;
          IPv6Forwarding = true;
          ConfigureWithoutCarrier = true;
          # Carve a /64 out of the Fios delegation for this network, and tell
          # clients about it. Subnet id is the VLAN id, so home is always
          # <prefix>:10::/64 no matter what prefix Fios hands us.
          DHCPPrefixDelegation = true;
          IPv6SendRA = true;
        };
        dhcpPrefixDelegationConfig = {
          UplinkInterface = ipam.wan.interface;
          SubnetId = toString home.ipv6SubnetId;
          Announce = true;
        };
        ipv6SendRAConfig = {
          RouterLifetimeSec = 1800;
          # RDNSS: IPv6-only clients, and anything that prefers RA over
          # DHCPv4 for resolver discovery, learn greennet here. The ULA rather
          # than the GUA, so it survives a Fios renumber.
          DNS = [ home.ulaGateway ];
          EmitDNS = true;
          # DNSSL, the v6 counterpart of the DHCPv4 domain-search option.
          Domains = [
            "lan.greencappuccino.net"
            "lan.shamrock.systems"
          ];
          EmitDomains = true;
        };
        # Advertise the ULA too, so internal addressing keeps working across a
        # Fios prefix change and while the WAN is down.
        ipv6Prefixes = [
          {
            Prefix = home.ula;
            AddressAutoconfiguration = true;
            OnLink = true;
          }
        ];
        linkConfig.RequiredForOnline = "no";
      };

      # --- Trunk to the Arista ---------------------------------------------
      # Several VLANs share this 10G run because greennet is in a different
      # room and only two cables reach it: transit untagged; management, power
      # and the edge switch's management tagged.
      systemd.network.netdevs."30-mgmt-vlan" = {
        netdevConfig = {
          Name = mgmt.interface;
          Kind = "vlan";
        };
        vlanConfig.Id = mgmt.vlan;
      };
      systemd.network.netdevs."30-swmgmt-vlan" = {
        netdevConfig = {
          Name = swmgmt.interface;
          Kind = "vlan";
        };
        vlanConfig.Id = swmgmt.vlan;
      };

      systemd.network.networks."30-shamrock-transit" = {
        matchConfig.Name = ipam.transit.interface;
        # Untagged on this link -- the trunk's native VLAN.
        address = [
          "${ipam.transit.greennet}/31"
          "${ipam.transit.ulaGreennet}/64"
          ipam.transit.linkLocalGreennet
        ];
        # power62 is declared with the rest of shamrock-power, in
        # services/shamrock-power.nix.
        vlan = [
          mgmt.interface
          ipam.networks.shamrock-power.vlanInterface
          swmgmt.interface
        ];
        networkConfig = {
          IPv6AcceptRA = false;
          LinkLocalAddressing = "ipv6";
          # FRR needs a link-local on the peering interface to build the IPv6
          # BGP next-hop; without one the session establishes and then resets
          # with "nexthop_set failed" and no prefixes are exchanged. networkd
          # did not reliably produce one here across the link flaps, so pin the
          # generation mode rather than leaving it to the default.
          IPv6LinkLocalAddressGenerationMode = "eui64";
          IPv4Forwarding = true;
          IPv6Forwarding = true;
          ConfigureWithoutCarrier = true;
        };
        linkConfig.RequiredForOnline = "no";
      };

      # --- Management VLAN, tagged on the trunk ----------------------------
      # BMCs, PDUs and the 10/100 kit on the TL-SG1024DE. greennet
      # holds the gateway, so the Arista only has to bridge this at L2 -- the
      # management network keeps working when the switch's routing does not.
      systemd.network.networks."40-shamrock-mgmt" = {
        matchConfig.Name = mgmt.interface;
        address = [
          "${mgmt.gateway}/${toString mgmtPrefixLen}"
          "${mgmt.ulaGateway}/64"
        ];
        networkConfig = {
          IPv6AcceptRA = false;
          LinkLocalAddressing = "ipv6";
          IPv4Forwarding = true;
          IPv6Forwarding = true;
          ConfigureWithoutCarrier = true;
        };
        linkConfig.RequiredForOnline = "no";
      };

      # --- The TL-SG1024DE's management, tagged on the trunk ---------------
      # greennet and the switch, nothing else (see ipam/default.nix). Nothing
      # is routed in or out -- the firewall names this interface nowhere --
      # and forwarding is off on it as well, so that stays true even under a
      # ruleset that fails to load.
      systemd.network.networks."40-shamrock-swmgmt" = {
        matchConfig.Name = swmgmt.interface;
        address = [ "${swmgmt.gateway}/${toString (prefixLenOf swmgmt.ipv4)}" ];
        networkConfig = {
          LinkLocalAddressing = "no";
          IPv4Forwarding = false;
          ConfigureWithoutCarrier = true;
        };
        linkConfig.RequiredForOnline = "no";
      };

      # --- Out-of-band: dedicated point-to-point link to Management1 -------
      # The one path to the switch that does not traverse the switch. Also
      # where ZTP bootstraps from, which is why it needs a DHCP-capable /29
      # rather than a /31.
      systemd.network.networks."50-shamrock-oob" = {
        matchConfig.Name = oob.interface;
        address = [
          "${oob.gateway}/${toString oobPrefixLen}"
          "${oob.ulaGateway}/64"
        ];
        networkConfig = {
          IPv6AcceptRA = false;
          LinkLocalAddressing = "ipv6";
          IPv4Forwarding = true;
          IPv6Forwarding = true;
          ConfigureWithoutCarrier = true;
        };
        linkConfig.RequiredForOnline = "no";
      };

      # --- Backup WAN: Andrena (IPv4-only) ---------------------------------
      # Secondary WAN behind a shared building MikroTik (192.168.2.0/23, no
      # IPv6 RA/DHCPv6, no DNS option in DHCPv4 offer). RouteMetric 2048 keeps
      # Fios (1024) primary while still providing kernel fallback if Fios loses
      # carrier or DHCP. router/failover.nix handles silent Fios blackouts
      # where carrier and DHCP stay up.
      systemd.network.networks."11-wan-backup" = {
        matchConfig.Name = ipam.wan.backupInterface;
        networkConfig = {
          DHCP = "ipv4";
          IPv6AcceptRA = false;
          LinkLocalAddressing = "no";
          IPMasquerade = "no";
          IPv4Forwarding = true;
          IPv6Forwarding = false;
        };
        dhcpV4Config = {
          UseDNS = false;
          UseRoutes = true;
          RouteMetric = 2048;
          ClientIdentifier = "mac";
        };
        linkConfig.RequiredForOnline = "no";
      };
    };
}
