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
  lib,
  ipam,
  keys,
}:

let
  inherit (builtins) concatStringsSep map;
  sw = ipam.switches.arista;
  ca = import ../../ci/_deploy-ca.nix;
  # CI logs in as `nixbot` with a certificate from the deploy CA, which only
  # an approval in grants can get (../../ci/deploy-ca.nix). The user has no
  # key of its own (a static one, keys.nixbotArista, went on 2026-12-16).
  ciUser = keys.deployCa != null;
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

  # `mtu` only where the network is jumbo: the SVI routes for it, and its
  # hosts send 9000-byte packets to the gateway. Switchports already pass
  # 9214-byte frames, so the ports themselves need nothing.
  #
  # Router advertisements are switched off on networks with no internet.
  # They carried a default router lifetime, so every host on them took an
  # IPv6 default route out of an isolated network (hellebore0 had three).
  # Hosts there are addressed statically from IPAM. `all` because without it
  # EOS still answers router solicitations.
  sviDefs = concatStringsSep "\n!\n" (
    map (
      n:
      concatStringsSep "\n" (
        [
          "interface Vlan${toString n.vlan}"
          "   description ${n.name} gateway"
          "   no autostate"
        ]
        ++ lib.optional (n.mtu != 1500) "   mtu ${toString n.mtu}"
        ++ [
          "   ip address ${n.gateway}/${prefixLen n.ipv4}"
          "   ipv6 enable"
          "   ipv6 address ${n.ulaGateway}/64"
        ]
        ++ lib.optional (!n.internet) "   ipv6 nd ra disabled all"
      )
    ) svis
  );

  # Hosts cabled straight to the switch. portfast because these are end
  # hosts: without it STP holds the port in listening/learning for ~30s after
  # every link-up, which is long enough to lose a DHCP exchange at boot.
  #
  # Server trunks tag every VLAN, the native one included (`native vlan
  # tag`), so an untagged frame from the host is dropped rather than landing
  # in VLAN 1. See ipam switches.arista.serverPorts for why nothing is native.
  serverPortDefs = concatStringsSep "\n!\n" (
    map (
      p:
      concatStringsSep "\n" (
        [
          "interface ${p.port}"
          "   description ${p.description or p.host}"
          "   switchport"
        ]
        ++ (
          if p.mode == "access" then
            [
              "   switchport mode access"
              "   switchport access vlan ${toString p.vlan}"
            ]
          else if p.mode == "trunk" then
            [
              "   switchport mode trunk"
              "   switchport trunk native vlan tag"
              "   switchport trunk allowed vlan ${concatStringsSep "," (map toString p.vlans)}"
            ]
          else
            throw "arista: ${p.port} has unknown mode '${p.mode}'"
        )
        # Honour PAUSE from a host that cannot take 10G: dandelion0's 5GbE
        # NIC behind a rate-adapting 10GBASE-T SFP+ sends pause frames when
        # its buffers fill, and EOS ignores them by default (see ipam).
        ++ lib.optional (p.flowcontrolReceive or false) "   flowcontrol receive on"
        ++ [ "   spanning-tree portfast" ]
      )
    ) sw.serverPorts
  );

  # Kubernetes clusters peer with the switch over BGP from their service
  # network, as dynamic neighbours: a listen range covers every node, so a
  # new node needs no switch change. One peer group per address family,
  # because a session carries only the family of its transport here.
  clusters = builtins.attrValues ipam.kubernetes.clusters;
  peerGroup = c: lib.toUpper c.name;
  peerGroup6 = c: "${peerGroup c}6";

  clusterPolicy = concatStringsSep "\n!\n" (
    map (c: ''
      ${concatStringsSep "\n" (
        lib.imap0 (
          i: m: "ip prefix-list ${peerGroup c}-IN seq ${toString (10 + i * 10)} permit ${m}"
        ) c.announcedIpv4
      )}
      ipv6 prefix-list ${peerGroup c}-IN6
      ${concatStringsSep "\n" (
        lib.imap0 (i: m: "   seq ${toString (10 + i * 10)} permit ${m}") c.announcedIpv6
      )}
      !
      route-map ${peerGroup c}-IN permit 10
         match ip address prefix-list ${peerGroup c}-IN
      !
      route-map ${peerGroup c}-IN6 permit 10
         match ipv6 address prefix-list ${peerGroup c}-IN6
      !
      ! The nodes need nothing from us: their default route is static.
      route-map ${peerGroup c}-OUT deny 10'') clusters
  );

  clusterNeighbours = concatStringsSep "\n" (
    map
      (c: ''
        neighbor ${peerGroup c} peer group
        neighbor ${peerGroup c} remote-as ${toString c.asn}
        neighbor ${peerGroup c} description ${c.name} kubernetes nodes
        neighbor ${peerGroup6 c} peer group
        neighbor ${peerGroup6 c} remote-as ${toString c.asn}
        neighbor ${peerGroup6 c} description ${c.name} kubernetes nodes v6
        bgp listen range ${c.bgpListen.ipv4} peer-group ${peerGroup c} remote-as ${toString c.asn}
        bgp listen range ${c.bgpListen.ipv6} peer-group ${peerGroup6 c} remote-as ${toString c.asn}'')
      clusters
  );
  clusterAf4 = concatStringsSep "\n" (
    map (c: ''
      neighbor ${peerGroup c} activate
      neighbor ${peerGroup c} route-map ${peerGroup c}-IN in
      neighbor ${peerGroup c} route-map ${peerGroup c}-OUT out'') clusters
  );
  clusterAf6 = concatStringsSep "\n" (
    map (c: ''
      neighbor ${peerGroup6 c} activate
      neighbor ${peerGroup6 c} route-map ${peerGroup c}-IN6 in
      neighbor ${peerGroup6 c} route-map ${peerGroup c}-OUT out'') clusters
  );

  # Re-indent a multi-line block to sit under a config mode.
  indent =
    pad: text:
    concatStringsSep "\n" (map (l: if l == "" then l else pad + l) (lib.splitString "\n" text));

  v4Advertise = concatStringsSep "\n" (map (n: "      network ${n.ipv4}") svis);
  v6Advertise = concatStringsSep "\n" (map (n: "      network ${n.ula}") svis);

  indexed =
    f:
    concatStringsSep "\n" (builtins.genList (i: f i (builtins.elemAt svis i)) (builtins.length svis));

  # Our own prefixes, then whatever the clusters may announce, so greennet
  # learns load balancers and the API address through us.
  clusterV4 = lib.concatMap (c: c.announcedIpv4) clusters;
  clusterV6 = lib.concatMap (c: c.announcedIpv6) clusters;
  nSvis = builtins.length svis;

  v4OutList =
    indexed (i: n: "ip prefix-list SHAMROCK-OUT seq ${toString (10 + i * 5)} permit ${n.ipv4}")
    + "\n"
    + concatStringsSep "\n" (
      lib.imap0 (
        i: m: "ip prefix-list SHAMROCK-OUT seq ${toString (10 + (nSvis + i) * 5)} permit ${m}"
      ) clusterV4
    );
  # EOS takes IPv6 prefix-lists as a config sub-mode, not the single-line form
  # IPv4 uses. Emitting the v4 shape is silently rejected on 4.28, leaving the
  # route-maps pointing at prefix-lists that do not exist -- and a route-map
  # matching a missing prefix-list denies everything, in both directions.
  v6OutList =
    indexed (i: n: "   seq ${toString (10 + i * 5)} permit ${n.ula}")
    + "\n"
    + concatStringsSep "\n" (
      lib.imap0 (i: m: "   seq ${toString (10 + (nSvis + i) * 5)} permit ${m}") clusterV6
    );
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
  ${
    lib.optionalString ciUser (
      ''
        ! CI (nixbot) for deploy-arista, through deploy-jump on greennet.
        username nixbot privilege 15 role network-admin nopassword
      ''
      + ''
        username nixbot ssh principal ${ca.aristaPrincipal}
      ''
    )
  }!
  ! SSH only from greennet's out-of-band address. EOS's SSH server answers on
  ! every address the switch has, and until 2026-12-16 it did: the transit
  ! and server-VLAN SVIs too, so every host, VM and pod on VLANs 30/40/50,
  ! the whole home network (greennet forwards home -> transit) and WARP
  ! could reach it. Every real login comes from greennet over Management1:
  ! `just arista` (-J greennet) and CI (deploy-jump -W), both as
  ! ${oob.gateway}. A service ACL is checked by the SSH server itself, at
  ! accept, so it filters no forwarded traffic and cuts no open session; a
  ! mistake here fails arista-deploy's verify (a fresh login from greennet)
  ! and reverts on the commit timer.
  ip access-list MGMT-SSH
     10 permit tcp host ${oob.gateway} any eq ssh
  !
  ipv6 access-list MGMT-SSH6
     10 permit tcp host ${oob.ulaGateway} any eq ssh
  !
  ${
    lib.optionalString (keys.deployCa != null) ''
      ! trusted-ca: the deploy CA (keys.deployCa), for CI's certificates. EOS
      ! reads it from a file in its ssh-ca-key: store, which config can't
      ! create: it was copied there by hand (see ../../ci/_deploy-ca.nix), and
      ! a switch reprovisioned by ZTP needs the same before the line takes.
    ''
  }! Keys and certificates only: no keyboard-interactive (the password prompt;
  ! EOS 4.28's default is `keyboard-interactive public-key`), and no empty
  ! passwords (default `auto`), since both users are `nopassword`. The serial
  ! console is unaffected. No SHA-1 key exchange or MACs: what is left of
  ! EOS's defaults is what any OpenSSH from the last decade picks first.
  ! (4.28.11M's defaults and forms: `show running-config all section
  ! management ssh`, 2026-12-16.)
  management ssh
     ip access-group MGMT-SSH in
     ipv6 access-group MGMT-SSH6 in
     idle-timeout 60
     authentication protocol public-key
     authentication empty-passwords deny
     key-exchange curve25519-sha256@libssh.org ecdh-sha2-nistp521 ecdh-sha2-nistp256 ecdh-sha2-nistp384
     mac hmac-sha2-512-etm@openssh.com hmac-sha2-256-etm@openssh.com hmac-sha2-512 hmac-sha2-256
  ${
    lib.optionalString (keys.deployCa != null) "   trusted-ca key public ${ca.aristaCaFile}\n"
  }   no shutdown
  !
  ! eAPI off. It was on (HTTPS, every address, like SSH) from the initial
  ! setup, and nothing uses it: arista-deploy and CI speak the CLI over SSH.
  management api http-commands
     shutdown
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
  ! Servers, as ipam.switches.arista.serverPorts gives them.
  ${serverPortDefs}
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
  ! Kubernetes clusters: accept only what each may announce.
  ${clusterPolicy}
  !
  router bgp ${toString sw.asn}
     router-id ${sw.transitIpv4}
     no bgp default ipv4-unicast
     maximum-paths 4
     neighbor ${t.greennet} remote-as ${toString ipam.asn.greennet}
     neighbor ${t.greennet} description greennet
     neighbor ${t.ulaGreennet} remote-as ${toString ipam.asn.greennet}
     neighbor ${t.ulaGreennet} description greennet-v6
  ${indent "   " clusterNeighbours}
     !
     address-family ipv4
        neighbor ${t.greennet} activate
        neighbor ${t.greennet} route-map GREENNET-IN in
        neighbor ${t.greennet} route-map GREENNET-OUT out
  ${indent "      " clusterAf4}
  ${v4Advertise}
     !
     address-family ipv6
        neighbor ${t.ulaGreennet} activate
        neighbor ${t.ulaGreennet} route-map GREENNET-IN6 in
        neighbor ${t.ulaGreennet} route-map GREENNET-OUT6 out
  ${indent "      " clusterAf6}
  ${v6Advertise}
  !
  end
''
