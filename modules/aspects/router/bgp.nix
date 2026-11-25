# eBGP between greennet and the Arista 7050TX over the transit /31.
#
# The Arista is the L3 gateway for every shamrock VLAN. It advertises those
# prefixes to us; we advertise a default back. greennet therefore knows how to
# reach the shamrock networks without holding any of their addresses, and
# east-west traffic between them stays on the switch.
#
# Note what this does *not* decide: learning a route to shamrock-cluster does
# not give it internet. That is the firewall's call (see ./firewall.nix), and
# the prefix-lists here are generated from the same IPAM data, so the two
# cannot drift.
#
# Inert until the Arista is cabled -- enp1s0f0 has no carrier yet.
{
  den.aspects.router-bgp.nixos =
    { lib, ... }:
    let
      ipam = import ../../../ipam;
      t = ipam.transit;

      # Only the prefixes IPAM says live behind the switch are accepted. If the
      # Arista announces anything else -- a default, someone's home prefix, a
      # typo -- we drop it rather than let it steer our routing table.
      #
      # That includes what the Kubernetes clusters announce through it: their
      # load balancers and API address, as /32s and /128s inside ranges IPAM
      # reserves (ipam.kubernetes). Pod and service ranges are never accepted.
      clusters = builtins.attrValues ipam.kubernetes.clusters;
      v4Matches = map (n: n.ipv4) ipam.routedNetworks ++ lib.concatMap (c: c.announcedIpv4) clusters;
      v6Matches = map (n: n.ula) ipam.routedNetworks ++ lib.concatMap (c: c.announcedIpv6) clusters;
      v4In = lib.imap0 (
        i: m: "ip prefix-list SHAMROCK-IN seq ${toString (10 + i * 5)} permit ${m}"
      ) v4Matches;
      v6In = lib.imap0 (
        i: m: "ipv6 prefix-list SHAMROCK-IN6 seq ${toString (10 + i * 5)} permit ${m}"
      ) v6Matches;
    in
    {
      services.frr = {
        bgpd.enable = true;
        config = ''
          frr defaults datacenter
          !
          router bgp ${toString ipam.asn.greennet}
           bgp router-id ${t.greennet}
           no bgp default ipv4-unicast
           neighbor ${t.arista} remote-as ${toString ipam.asn.arista}
           neighbor ${t.arista} description arista-7050tx
           neighbor ${t.ulaArista} remote-as ${toString ipam.asn.arista}
           neighbor ${t.ulaArista} description arista-7050tx-v6
           !
           address-family ipv4 unicast
            neighbor ${t.arista} activate
            neighbor ${t.arista} default-originate
            neighbor ${t.arista} route-map ARISTA-IN in
            neighbor ${t.arista} route-map ARISTA-OUT out
           exit-address-family
           !
           address-family ipv6 unicast
            neighbor ${t.ulaArista} activate
            neighbor ${t.ulaArista} default-originate
            neighbor ${t.ulaArista} route-map ARISTA-IN6 in
            neighbor ${t.ulaArista} route-map ARISTA-OUT6 out
           exit-address-family
          !
          ${lib.concatStringsSep "\n" v4In}
          ip prefix-list DEFAULT-OUT seq 10 permit 0.0.0.0/0
          !
          ${lib.concatStringsSep "\n" v6In}
          ipv6 prefix-list DEFAULT-OUT6 seq 10 permit ::/0
          !
          ! FRR's ebgp-requires-policy means an eBGP session exchanges nothing
          ! without an explicit route-map in each direction.
          route-map ARISTA-IN permit 10
           match ip address prefix-list SHAMROCK-IN
          !
          route-map ARISTA-OUT permit 10
           match ip address prefix-list DEFAULT-OUT
          !
          route-map ARISTA-IN6 permit 10
           match ipv6 address prefix-list SHAMROCK-IN6
          !
          route-map ARISTA-OUT6 permit 10
           match ipv6 address prefix-list DEFAULT-OUT6
          !
        '';
      };
    };
}
