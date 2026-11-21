# EOS startup-config for the Shamrock 7050TX, generated from ipam/default.nix.
#
# Delivered by ZTP: greennet's Kea hands out DHCP option 67 pointing at this
# file over HTTP, the switch downloads it, writes it to flash and reboots into
# it. See modules/aspects/router/ztp.nix.
#
# Because it is generated from the same IPAM data as greennet's FRR
# prefix-lists and nftables egress sets, the switch and the router cannot
# disagree about a prefix or an ASN.
#
# Returns the config as a plain string.
{
  ipam ? import ../ipam,
  keys ? import ../keys,
}:

let
  inherit (builtins) concatStringsSep map;
  sw = ipam.switches.arista;
  t = ipam.transit;
  mgmt = ipam.networks.shamrock-mgmt;
  oob = ipam.networks.shamrock-oob;
  power = ipam.networks.shamrock-power;
  swmgmt = ipam.networks.shamrock-swmgmt;
  edge = ipam.switches.easysmart;

  # "10.40.0.0/24" -> "24"
  prefixLen = cidr: builtins.elemAt (builtins.split "/" cidr) 2;

  # Networks this switch is the L3 gateway for. shamrock-mgmt and shamrock-oob
  # are deliberately absent: greennet holds those gateways so management does
  # not depend on this switch routing correctly.
  svis = ipam.routedNetworks;

  vlanDefs = concatStringsSep "\n!\n" (
    map (n: ''
      vlan ${toString n.vlan}
         name ${n.name}'') svis
  );

  sviDefs = concatStringsSep "\n!\n" (
    map (n: ''
      interface Vlan${toString n.vlan}
         description ${n.name} gateway
         no autostate
         ip address ${n.gateway}/${prefixLen n.ipv4}
         ipv6 enable
         ipv6 address ${n.ulaGateway}/64'') svis
  );

  # Hosts cabled straight to the switch. portfast because these are end
  # hosts: without it STP holds the port in listening/learning for ~30s after
  # every link-up, which is long enough to lose a DHCP exchange at boot.
  accessPortDefs = concatStringsSep "\n!\n" (
    map (p: ''
      interface ${p.port}
         description ${p.description or p.host}
         switchport
         switchport mode access
         switchport access vlan ${toString p.vlan}
         spanning-tree portfast'') sw.accessPorts
  );

  v4Advertise = concatStringsSep "\n" (map (n: "      network ${n.ipv4}") svis);
  v6Advertise = concatStringsSep "\n" (map (n: "      network ${n.ula}") svis);

  indexed =
    f:
    concatStringsSep "\n" (builtins.genList (i: f i (builtins.elemAt svis i)) (builtins.length svis));

  v4OutList = indexed (
    i: n: "ip prefix-list SHAMROCK-OUT seq ${toString (10 + i * 5)} permit ${n.ipv4}"
  );
  # EOS takes IPv6 prefix-lists as a config sub-mode, not the single-line form
  # IPv4 uses. Emitting the v4 shape is silently rejected on 4.28, leaving the
  # route-maps pointing at prefix-lists that do not exist -- and a route-map
  # matching a missing prefix-list denies everything, in both directions.
  v6OutList = indexed (i: n: "   seq ${toString (10 + i * 5)} permit ${n.ula}");
in
''
  ! ${sw.hostname} -- ${sw.model} running EOS ${sw.eosVersion}
  ! Generated from ipam/default.nix. Do not edit on the switch; edit the IPAM
  ! data and re-deliver, or this will be overwritten on the next provision.
  !
  hostname ${sw.hostname}
  !
  ! Fans: see ipam/default.nix for the full reasoning. The replacement fans do
  ! not respond to PWM, so the command is pinned to what they actually deliver.
  ! Anything higher makes EOS declare them Failed and shut the switch down.
  environment fan-speed override ${toString sw.fanSpeedPercent}
  !
  ! Time from greennet over the out-of-band link, so it keeps working when the
  ! trunk is down. This switch runs an EOL image and is deliberately denied
  ! internet access, so it has no other source.
  ntp server ${oob.gateway} prefer
  !
  no aaa root
  username admin privilege 15 role network-admin nopassword
  username admin ssh-key ${keys.shamrock}
  !
  management ssh
     idle-timeout 60
     no shutdown
  !
  management api http-commands
     protocol https
     no shutdown
  !
  ! ---------------------------------------------------------------------------
  ! Out-of-band. Management1 is CPU-attached, so it keeps answering when the
  ! switching ASIC or the VLAN config does not, and it has its own cable to
  ! greennet -- the only path off this switch that does not depend on this
  ! switch. ZTP bootstraps over this link too.
  ! ---------------------------------------------------------------------------
  interface Management1
     description oob :: greennet ${oob.interface}
     ip address ${sw.oobIpv4}/${toString sw.oobPrefixLength}
     ipv6 enable
     ipv6 address ${sw.oobUla}/64
  !
  ! ---------------------------------------------------------------------------
  ! The 10G run to greennet is a trunk: transit untagged on the native VLAN,
  ! management tagged. greennet is in another room with only two cables to it,
  ! and this is what lets the management network reach its gateway without a
  ! third run.
  !
  ! MTU left at the default. Raising it here without raising it on greennet at
  ! the same time causes intermittent, hard-to-diagnose blackholing.
  ! ---------------------------------------------------------------------------
  vlan ${toString sw.transitVlan}
     name transit
  !
  vlan ${toString mgmt.vlan}
     name ${mgmt.name}
  !
  vlan ${toString power.vlan}
     name ${power.name}
  !
  vlan ${toString swmgmt.vlan}
     name ${swmgmt.name}
  !
  interface ${sw.uplinkPort}
     description trunk :: greennet ${t.interface}
     switchport
     switchport mode trunk
     switchport trunk native vlan ${toString sw.transitVlan}
     switchport trunk allowed vlan ${toString sw.transitVlan},${toString mgmt.vlan},${toString power.vlan},${toString swmgmt.vlan}
  !
  ! The rack's ${edge.model}, for everything that cannot link at 1G/10G here:
  ! the 10/100 management kit and the NUT Pis. Its management CPU answers only
  ! untagged frames, so the VLAN it is managed on rides this trunk untagged --
  ! and the native VLAN is read from the same IPAM field as that switch's port
  ! ${toString edge.uplinkPort} config, so the two ends cannot disagree.
  interface ${edge.aristaPort}
     description trunk :: ${edge.hostname} port ${toString edge.uplinkPort}
     switchport
     switchport mode trunk
     switchport trunk native vlan ${toString edge.uplinkNativeVlan}
     switchport trunk allowed vlan ${toString mgmt.vlan},${toString power.vlan},${toString swmgmt.vlan}
  !
  ! Servers, each untagged in the one VLAN ipam.switches.arista.accessPorts
  ! gives it.
  ${accessPortDefs}
  !
  ! BGP peering interface with greennet. /31 per RFC 3021 -- point to point.
  interface Vlan${toString sw.transitVlan}
     description transit :: greennet ${t.interface}
     no autostate
     ip address ${sw.transitIpv4}/31
     ipv6 enable
     ipv6 address ${sw.transitUla}/64
  !
  ! VLAN ${toString mgmt.vlan} deliberately has no SVI. greennet holds that
  ! gateway (${mgmt.gateway}), so this switch only bridges it at L2 -- which is
  ! why the management network keeps working when this switch's routing does not.
  !
  ! VLAN ${toString power.vlan} has no SVI either, for a different reason: with
  ! greennet as the only gateway, nothing leaves the NUT nodes' segment without
  ! crossing greennet's firewall. An SVI here would route them straight onto
  ! every shamrock VLAN.
  !
  ! Nor does VLAN ${toString swmgmt.vlan}: it exists so that the only thing that can
  ! reach the ${edge.model}'s management is greennet itself.
  !
  ! ---------------------------------------------------------------------------
  ! Shamrock VLANs. `no autostate` keeps each SVI up even with no member ports,
  ! so the prefixes are advertised -- and the whole design is verifiable --
  ! before any servers are cabled.
  ! ---------------------------------------------------------------------------
  ${vlanDefs}
  !
  ${sviDefs}
  !
  ip routing
  ipv6 unicast-routing
  !
  ! Floating static default over the out-of-band link, so the switch can still
  ! answer management traffic when BGP is down. The BGP-learned default must
  ! stay preferred: it is the 10G path, and Management1 is CPU-attached, so
  ! routed traffic cannot leave through it at all -- with this route active,
  ! everything behind the SVIs is cut off from anything not directly connected.
  !
  ! 250, not 200: EOS gives eBGP routes a distance of 200 by default (not
  ! Cisco's 20), and on a tie the static wins. At 200 this route silently
  ! shadowed the BGP default.
  ip route 0.0.0.0/0 ${oob.gateway} 250
  !
  ! ---------------------------------------------------------------------------
  ! Route policy. We accept only a default from greennet and announce only our
  ! own prefixes -- the mirror of the filtering greennet applies to us, so a
  ! mistake on either side stays local.
  ! ---------------------------------------------------------------------------
  ip prefix-list DEFAULT-IN seq 10 permit 0.0.0.0/0
  ipv6 prefix-list DEFAULT-IN6
     seq 10 permit ::/0
  !
  ${v4OutList}
  !
  ipv6 prefix-list SHAMROCK-OUT6
  ${v6OutList}
  !
  route-map GREENNET-IN permit 10
     match ip address prefix-list DEFAULT-IN
  !
  route-map GREENNET-OUT permit 10
     match ip address prefix-list SHAMROCK-OUT
  !
  route-map GREENNET-IN6 permit 10
     match ipv6 address prefix-list DEFAULT-IN6
  !
  route-map GREENNET-OUT6 permit 10
     match ipv6 address prefix-list SHAMROCK-OUT6
  !
  router bgp ${toString sw.asn}
     router-id ${sw.transitIpv4}
     no bgp default ipv4-unicast
     maximum-paths 4
     neighbor ${t.greennet} remote-as ${toString ipam.asn.greennet}
     neighbor ${t.greennet} description greennet
     neighbor ${t.ulaGreennet} remote-as ${toString ipam.asn.greennet}
     neighbor ${t.ulaGreennet} description greennet-v6
     !
     address-family ipv4
        neighbor ${t.greennet} activate
        neighbor ${t.greennet} route-map GREENNET-IN in
        neighbor ${t.greennet} route-map GREENNET-OUT out
  ${v4Advertise}
     !
     address-family ipv6
        neighbor ${t.ulaGreennet} activate
        neighbor ${t.ulaGreennet} route-map GREENNET-IN6 in
        neighbor ${t.ulaGreennet} route-map GREENNET-OUT6 out
  ${v6Advertise}
  !
  end
''
