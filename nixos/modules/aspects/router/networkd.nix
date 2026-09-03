# greennet's dataplane: systemd-networkd replacing NetworkManager.
#
# Interfaces come from the IPAM file rather than being spelled out here, so the
# address plan has exactly one home.
#
# Only `gatewayOn = "greennet"` networks become interfaces. The shamrock VLANs
# are the Arista's job -- greennet reaches them as BGP routes over the transit
# /31, and has no address in them at all.
{
  den.aspects.router-networkd.nixos =
    { lib, ... }:
    let
      ipam = import ../../../ipam;
      home = ipam.networks.home;
      homePrefixLen = lib.toInt (lib.last (lib.splitString "/" home.ipv4));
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

      # --- Home LAN: untagged on its own port ------------------------------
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
          # Hand out ourselves as the DNS server slot later; for now clients
          # get DNS from DHCPv4. RA still carries the default route.
          RouterLifetimeSec = 1800;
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

      # --- Transit to the Arista (no carrier until it is cabled) -----------
      systemd.network.networks."30-shamrock-transit" = {
        matchConfig.Name = ipam.transit.interface;
        address = [
          "${ipam.transit.greennet}/31"
          "${ipam.transit.ulaGreennet}/64"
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

      # Spare ports: bring them up but leave them unconfigured, so plugging
      # something in does not silently do anything.
      systemd.network.networks."90-unmanaged" = {
        matchConfig.Name = "enp4s0f0 enp4s0f1";
        linkConfig.RequiredForOnline = "no";
        networkConfig.LinkLocalAddressing = "no";
      };
    };
}
