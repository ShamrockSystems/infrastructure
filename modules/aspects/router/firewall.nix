# greennet's packet filter and NAT, written with notnft's typed DSL.
#
# The important policy lives here, not in the routing: greennet *learns* routes
# to shamrock-cluster and shamrock-storage over BGP, and terminates
# shamrock-mgmt directly, so all three are reachable. What stops them reaching
# the internet is that they are neither forwarded to WAN nor masqueraded.
# "No internet" is a firewall property, not a routing one.
#
# The internet=true networks behind the Arista have only ULA, so their IPv6
# egress is NAT66'd here (the `nat6` table). That is the one place IPv6 is
# translated.
#
# notnft emits nftables JSON and NixOS's networking.nftables only consumes
# text, so we own the apply path: a systemd unit running `nft -j -f`, with an
# `nft -c -j -f` dry run first to replace the validation that the stock
# networking.nftables.checkRuleset module would have provided.
{ inputs, ipam, ... }:
{
  den.aspects.router-firewall.nixos =
    {
      config,
      pkgs,
      lib,
      ...
    }:
    let
      # The Cloudflare tunnel connector's user and the one network WARP may
      # reach through it (services/greennet-tunnel.nix). Taken from config so
      # the rule cannot name a user that does not exist -- nft would refuse
      # the whole ruleset at load.
      tunnelUser = config.users.users.cloudflared.name;

      # What WARP devices may reach through that connector (ipam.warp): one
      # rule per target and protocol, ports as IPAM gives them.
      warpRules =
        with notnft.dsl;
        with payload;
        builtins.concatMap (
          t:
          let
            dst = is.eq ip.daddr (cidr t.ipv4);
          in
          if t.tcp == null && t.udp == null then
            [
              [
                dst
                accept
              ]
            ]
          else
            lib.optional (t.tcp != [ ]) [
              dst
              (is.eq tcp.dport (set t.tcp))
              accept
            ]
            ++ lib.optional (t.udp != [ ]) [
              dst
              (is.eq udp.dport (set t.udp))
              accept
            ]
        ) ipam.warp.targets;
      notnft = inputs.notnft.lib.x86_64-linux;

      wan = ipam.wan.interface;
      wanBackup = ipam.wan.backupInterface;
      wans = [
        wan
        wanBackup
      ];
      home = ipam.networks.home;
      transit = ipam.transit;
      mgmt = ipam.networks.shamrock-mgmt;
      oob = ipam.networks.shamrock-oob;
      power = ipam.networks.shamrock-power;
      swmgmt = ipam.networks.shamrock-swmgmt;
      wgHerdr = ipam.agentOverlay;
      wgDeploy = ipam.deployOverlay;

      # shamrock-power arrives two ways (see ipam/default.nix): VLAN 62 from
      # the Arista, and the WireGuard overlay. Policy treats them as one.
      powerIfs = [
        power.interface
        power.vlanInterface
      ];

      # The networks the Arista routes for -- where servers running upsmon as
      # NUT secondaries live.
      serverV4 = map (n: notnft.dsl.cidr n.ipv4) ipam.routedNetworks;

      # The only host allowed to reach the coordinator through its tunnel.
      ha = ipam.reservationByName home "home-assistant";

      # The GPU node serving the LLM API (services/llm-gateway.nix).
      dandelion0 = ipam.staticByName ipam.networks.shamrock-internet "dandelion0";

      # Where herdr's WireGuard handshakes come from (see the input rule).
      wgHerdrSources = map (
        n: ipam.staticByName ipam.networks.shamrock-internet n
      ) ipam.kubernetes.clusters.hellebore.nodes;

      # Source prefixes allowed to egress. Everything else that arrives on the
      # transit link is deliberately not in this set.
      internetV4 = map (n: notnft.dsl.cidr n.ipv4) ipam.internetNetworks;

      # Networks allowed the internet that have no GUA: the ones behind the
      # Arista. The Fios /56 is delegated to us and changes when Fios
      # renumbers, and nothing routes a piece of it to the switch, so their
      # hosts (and the Kubernetes pods masqueraded behind them) hold only ULA.
      # Their IPv6 egress is masqueraded here instead (NAT66), to greennet's
      # own WAN address. Home is not in this set: it has a GUA.
      nat66Ula = map (n: notnft.dsl.cidr n.ula) (
        builtins.filter (n: n.gatewayOn == "arista") ipam.internetNetworks
      );

      fwRuleset =
        with notnft.dsl;
        with payload;
        notnft.dsl.ruleset {
          filter = add table { family = f: f.inet; } {
            # ---- input: what greennet itself accepts -------------------
            input =
              add chain
                {
                  type = f: f.filter;
                  hook = f: f.input;
                  prio = f: f.filter;
                  policy = f: f.drop;
                }
                [
                  (vmap ct.state {
                    established = accept;
                    related = accept;
                    invalid = drop;
                  })
                ]
                [ (is.eq meta.iifname "lo") accept ]

                # The TL-SG1024DE's management VLAN: nothing it starts is
                # accepted, ping included. greennet talking *to* the switch is
                # output, and the replies pass as established above. See
                # shamrock-swmgmt in ipam/default.nix.
                [ (is.eq meta.iifname swmgmt.interface) drop ]

                # ICMPv6 must be permissive or IPv6 simply does not work --
                # neighbour discovery, RA and MLD all ride on it.
                [
                  (is.eq ip6.nexthdr (f: f.ipv6-icmp))
                  accept
                ]
                [
                  (is.eq ip.protocol (f: f.icmp))
                  accept
                ]

                # DHCPv6 client: this is how the Fios /56 arrives.
                [ (is.eq meta.iifname wan) (is.eq udp.dport 546) accept ]

                # The home LAN is trusted, as on any home router. This is also
                # what guarantees SSH keeps working during a bad ruleset.
                [ (is.eq meta.iifname home.interface) accept ]

                # Transit: BGP from the Arista peer only (both families). SSH
                # on transit is dropped -- operator SSH arrives from home or
                # oob, and coding-agent SSH arrives over wg-herdr.
                [
                  (is.eq meta.iifname transit.interface)
                  (is.eq ip.saddr (cidr "${transit.arista}/32"))
                  (is.eq tcp.dport 179)
                  accept
                ]
                [
                  (is.eq meta.iifname transit.interface)
                  (is.eq ip6.saddr (cidr "${transit.ulaArista}/128"))
                  (is.eq tcp.dport 179)
                  accept
                ]

                # herdr's WireGuard overlay. The KubeVirt VM is masqueraded
                # behind whichever hellebore node runs its pod (pods are
                # masqueraded to their node), and WireGuard roams with it
                # across live migrations. dandelion0 was a source too while
                # herdr was its MicroVM (until 2026-12).
                [
                  (is.eq meta.iifname transit.interface)
                  (is.eq ip.saddr (set (map (h: cidr "${h.ipAddress}/32") wgHerdrSources)))
                  (is.eq udp.dport wgHerdr.listenPort)
                  accept
                ]

                # CI's overlay (wg-deploy, services/wg-deploy.nix): nixbot is a
                # KubeVirt VM too, masqueraded to its node the same way.
                [
                  (is.eq meta.iifname transit.interface)
                  (is.eq ip.saddr (set (map (h: cidr "${h.ipAddress}/32") wgHerdrSources)))
                  (is.eq udp.dport wgDeploy.listenPort)
                  accept
                ]

                # On it, only ssh from nixbot: `deploy` (greennet's own
                # switch) and `deploy-jump` (to the NUT Pis).
                [
                  (is.eq meta.iifname wgDeploy.interface)
                  (is.eq ip.saddr (cidr "${wgDeploy.peers.nixbot.ipAddress}/32"))
                  (is.eq tcp.dport 22)
                  accept
                ]

                # Agent overlay (wg-herdr): only SSH (agent-ro / agent-jump /
                # Tier 2 CA) and the NanoKVM MCP proxy. Nothing else on
                # greennet is exposed, and nothing is forwarded off this link.
                [
                  (is.eq meta.iifname wgHerdr.interface)
                  (is.eq ip.saddr (cidr "${wgHerdr.peers.herdr.ipAddress}/32"))
                  (is.eq tcp.dport (set [
                    22
                    wgHerdr.mcpProxyPort
                  ]))
                  accept
                ]

                # Management VLAN: DHCP and ssh only. Deliberately narrow -- BMCs
                # and switch management planes are not trustworthy kit.
                [ (is.eq meta.iifname mgmt.interface) (is.eq udp.dport 67) accept ]
                [ (is.eq meta.iifname mgmt.interface) (is.eq tcp.dport 22) accept ]

                # NTP for everything downstream. The switch is EOL and kept off
                # the internet, and the isolated networks have no egress at
                # all, so greennet is their only time source.
                [
                  (is.eq meta.iifname (set [
                    home.interface
                    mgmt.interface
                    oob.interface
                    transit.interface
                  ]))
                  (is.eq udp.dport 123)
                  accept
                ]

                # The rack NUT nodes have no RTC and no other time source, and
                # get nothing else from greennet: no DNS (timesyncd is pointed
                # at an address), no ssh, no DHCP (addresses are static).
                [
                  (is.eq meta.iifname power.vlanInterface)
                  (is.eq udp.dport 123)
                  accept
                ]

                # DNS, same reach as NTP: greennet is authoritative for the
                # lan.* zones and the only resolver the isolated networks can
                # use. Keyed on iifname, so the WAN can never reach it and this
                # cannot become an open resolver. TCP as well as UDP -- answers
                # larger than the UDP limit fall back to it.
                [
                  (is.eq meta.iifname (set [
                    home.interface
                    mgmt.interface
                    oob.interface
                    transit.interface
                  ]))
                  (is.eq udp.dport 53)
                  accept
                ]
                [
                  (is.eq meta.iifname (set [
                    home.interface
                    mgmt.interface
                    oob.interface
                    transit.interface
                  ]))
                  (is.eq tcp.dport 53)
                  accept
                ]

                # Out-of-band link: additionally serves ZTP over HTTP.
                [ (is.eq meta.iifname oob.interface) (is.eq udp.dport 67) accept ]
                [
                  (is.eq meta.iifname oob.interface)
                  (is.eq tcp.dport (set [
                    22
                    80
                  ]))
                  accept
                ]

            # WAN gets nothing else.
            ;

            # ---- forward: the segmentation policy ----------------------
            forward =
              add chain
                {
                  type = f: f.filter;
                  hook = f: f.forward;
                  prio = f: f.filter;
                  policy = f: f.drop;
                }
                [
                  (vmap ct.state {
                    established = accept;
                    related = accept;
                    invalid = drop;
                  })
                ]

                # Explicit deny first, so a later broad accept cannot undo it.
                #
                # Nothing is routed to or from the edge switch's management:
                # the one path to it is greennet itself, over an ssh forward.
                [ (is.eq meta.iifname swmgmt.interface) drop ]
                [ (is.eq meta.oifname swmgmt.interface) drop ]

                # Agent overlay terminates on greennet (SSH bastion + MCP
                # proxy): nothing is ever forwarded to or from wg-herdr.
                [ (is.eq meta.iifname wgHerdr.interface) drop ]
                [ (is.eq meta.oifname wgHerdr.interface) drop ]
                # The same for CI's overlay: deploy-jump's forwards are sshd's
                # own connections, not routed packets.
                [ (is.eq meta.iifname wgDeploy.interface) drop ]
                [ (is.eq meta.oifname wgDeploy.interface) drop ]

                # IPv4: only internet=true sources may reach either WAN.
                [
                  (is.eq meta.oifname (set wans))
                  (is.ne ip.saddr (set internetV4))
                  drop
                ]
                # IPv6: ULA is not globally routable and is how every isolated
                # network is addressed, so it must never egress -- except from
                # the internet=true networks behind the Arista, which have
                # nothing but ULA and are NAT66'd below (primary WAN only;
                # Andrena is IPv4-only). Otherwise only networks we hand a GUA
                # to have a source that survives this, which is what makes the
                # isolated ones isolated.
                [
                  (is.eq meta.oifname wan)
                  (is.eq ip6.saddr (set nat66Ula))
                  accept
                ]
                [
                  (is.eq meta.oifname (set wans))
                  (is.eq ip6.saddr (cidr ipam.ulaPrefix))
                  drop
                ]

                # Egress for the networks that are allowed it. The backup WAN
                # only accepts IPv4 (it has no IPv6 service).
                [ (is.eq meta.oifname wan) accept ]
                [
                  (is.eq meta.oifname wanBackup)
                  (is.eq ip.saddr (set internetV4))
                  accept
                ]

                # Home Assistant: NUT on the power network and the LLM
                # API on dandelion0, and nothing else on the shamrock side.
                # These rules sit ahead of the broad home accepts below, which
                # would otherwise let HA reach mgmt, oob and everything behind
                # the Arista like any other home device. See ipam/default.nix
                # for why NUT lives on its own network.
                [
                  (is.eq meta.iifname home.interface)
                  (is.eq meta.oifname (set powerIfs))
                  (is.eq ip.saddr (cidr "${ha.ipAddress}/32"))
                  (is.eq tcp.dport 3493)
                  accept
                ]
                [
                  (is.eq meta.iifname home.interface)
                  (is.eq meta.oifname transit.interface)
                  (is.eq ip.saddr (cidr "${ha.ipAddress}/32"))
                  (is.eq ip.daddr (cidr "${dandelion0.ipAddress}/32"))
                  (is.eq tcp.dport 8080)
                  accept
                ]
                [
                  (is.eq meta.iifname home.interface)
                  (is.eq ip.saddr (cidr "${ha.ipAddress}/32"))
                  (is.eq meta.oifname (
                    set (
                      [
                        transit.interface
                        mgmt.interface
                        oob.interface
                      ]
                      ++ powerIfs
                    )
                  ))
                  drop
                ]

                # Home may reach the shamrock side (you administer from home);
                # the shamrock side may not initiate back into home.
                [
                  (is.eq meta.iifname home.interface)
                  (is.eq meta.oifname transit.interface)
                  accept
                ]

                # Home may also reach management, the switch's out-of-band
                # address and the NUT nodes. Not the reverse: management kit
                # initiating into the home network is never something we want.
                [
                  (is.eq meta.iifname home.interface)
                  (is.eq meta.oifname (
                    set (
                      [
                        mgmt.interface
                        oob.interface
                      ]
                      ++ powerIfs
                    )
                  ))
                  accept
                ]

                # The SLZB-MR3U coordinator, reached through its WireGuard
                # tunnel. See modules/aspects/services/slzb-mr3u.nix for
                # why a device on br-home is reached through a tunnel at all.
                #
                # Short version: with bind_wg the radio sockets are bound only
                # to the tunnel address, so reaching them means routing through
                # us -- which is the point, because br-home itself is
                # unfilterable. Home Assistant is the only thing allowed
                # through, and only to the two radio ports.
                #
                [
                  (is.eq meta.iifname home.interface)
                  (is.eq meta.oifname "wg0")
                  (is.eq ip.saddr (cidr "${ha.ipAddress}/32"))
                  (is.eq tcp.dport (set [
                    6638
                    7638
                  ]))
                  accept
                ]

                # Servers behind the Arista to NUT, for upsmon running as a
                # secondary of the UPS that feeds them. The only way from the
                # shamrock side into the power network, and only to upsd.
                #
                # Nothing here accepts traffic *from* the power network: no rule
                # matches iifname power62 or wg-power, so the policy drop is
                # what keeps a NUT node off the BMCs, the servers and the WAN.
                # Its replies to the flows above pass as established.
                [
                  (is.eq meta.iifname transit.interface)
                  (is.eq meta.oifname (set powerIfs))
                  (is.eq ip.saddr (set serverV4))
                  (is.eq tcp.dport 3493)
                  accept
                ]

                # East-west between shamrock networks that hairpins through us.
                # Normally the Arista handles this locally and it never appears.
                [
                  (is.eq meta.iifname transit.interface)
                  (is.eq meta.oifname transit.interface)
                  accept
                ];

            # ---- output: open, except for the tunnel connector ----------
            #
            # cloudflared (services/greennet-tunnel.nix) carries WARP traffic
            # from outside and opens its connections from greennet itself, so
            # none of the forward-chain segmentation applies to it. Its sockets
            # get their own allowlist instead: loopback (the resolved stub), the
            # Cloudflare edge over the WAN, and the WARP targets in
            # ipam.warp with their ports. Everything else it tries is dropped,
            # so a compromised or misrouted tunnel cannot reach mgmt, oob,
            # power, swmgmt, the switches, or anything at home but HA.
            #
            # Loopback is matched by address, not `oifname lo`: a connection
            # to any of greennet's own addresses also leaves through lo, so
            # the interface match would have let WARP reach every socket on
            # greennet the moment one of its addresses was routed.
            output =
              add chain
                {
                  type = f: f.filter;
                  hook = f: f.output;
                  prio = f: f.filter;
                  policy = f: f.accept;
                }
                [
                  (is.eq meta.skuid tunnelUser)
                  (jump "tunnel_out")
                ]
                [ accept ];

            # notnft chains take their rules as successive arguments, so the
            # generated WARP rules are applied one by one with a fold.
            tunnel_out =
              (builtins.foldl' (chain: rule: chain rule) (add chain
                [
                  (vmap ct.state {
                    established = accept;
                    related = accept;
                    invalid = drop;
                  })
                ]
                [ (is.eq ip.daddr (cidr "127.0.0.0/8")) accept ]
                [ (is.eq ip6.daddr (cidr "::1/128")) accept ]
                # The edge: 7844 for the tunnel itself (QUIC or HTTP/2), 443
                # for the API calls cloudflared makes when it starts. Allow
                # both WANs so the tunnel reconnects across failover.
                [
                  (is.eq meta.oifname (set wans))
                  (is.eq meta.l4proto (
                    f:
                    with f;
                    set [
                      tcp
                      udp
                    ]
                  ))
                  (is.eq th.dport (set [
                    443
                    7844
                  ]))
                  accept
                ]
              ) warpRules)
                [
                  (counter {
                    packets = 0;
                    bytes = 0;
                  })
                  drop
                ];
          };

          # ---- NAT66, for ULA-only networks allowed the internet. --------
          #
          # Masquerade picks greennet's WAN GUA (SLAAC on the WAN link), the
          # same source greennet's own IPv6 traffic leaves with. Nothing else
          # is translated: home holds GUAs from the delegated prefix.
          nat6 = add table { family = f: f.ip6; } {
            postrouting =
              add chain
                {
                  type = f: f.nat;
                  hook = f: f.postrouting;
                  prio = f: f.srcnat;
                  policy = f: f.accept;
                }
                [
                  (is.eq meta.oifname wan)
                  (is.eq ip6.saddr (set nat66Ula))
                  masquerade
                ];
          };

          # ---- NAT44. ------------------------------------------------------
          nat = add table { family = f: f.ip; } {
            postrouting =
              add chain
                {
                  type = f: f.nat;
                  hook = f: f.postrouting;
                  prio = f: f.srcnat;
                  policy = f: f.accept;
                }
                [
                  (is.eq meta.oifname (set wans))
                  (is.eq ip.saddr (set internetV4))
                  masquerade
                ]

                # Source-NAT into the SLZB-MR3U's tunnel.
                #
                # Required, not tidiness. Without it Home Assistant's packets
                # arrive at the ESP32 still sourced from 10.10.2.1, which is
                # on-link on the device's own ethernet interface -- so the reply
                # leaves over ethernet instead of the tunnel, from the wrong
                # address, and the session never completes. Masqueraded to
                # greennet's wg0 address the reply has nowhere to go but back
                # through the tunnel.
                #
                # It also collapses the device's peer_allowed_ips to a single
                # /32, since everything now arrives from one address.
                #
                [ (is.eq meta.oifname "wg0") masquerade ]

                # And into the power overlay, for the same reason: every home
                # address is on-link for a NUT node's underlay interface, so
                # without this its replies leave over ethernet, not the tunnel.
                # Only the overlay: on VLAN 62 a node's default route is us, so
                # replies come back the way they went.
                [ (is.eq meta.oifname power.interface) masquerade ];
          };
        };

      # notnft has a `compileRuleset` that emits nftables *text*, which would
      # have let us feed networking.nftables directly -- but it is unfinished
      # (compile.nix still throws "todo" for most objects and fails on even a
      # trivial ruleset). So we take the JSON path the README describes.
      #
      # A leading `flush ruleset` makes this one atomic replacement rather than
      # a layer on top of whatever was loaded before.
      rulesetFile = pkgs.writeText "greennet-nftables.json" (
        builtins.toJSON {
          nftables = [ { flush.ruleset = null; } ] ++ fwRuleset.nftables;
        }
      );
    in
    {
      # We own the whole ruleset; the stock helpers would fight it.
      networking.firewall.enable = false;
      networking.nftables.enable = false;

      environment.systemPackages = [ pkgs.nftables ];

      systemd.services.greennet-firewall = {
        description = "greennet nftables ruleset";
        wantedBy = [ "multi-user.target" ];
        after = [ "network-pre.target" ];
        before = [ "systemd-networkd.service" ];
        wants = [ "network-pre.target" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
          # Losing networking.nftables.checkRuleset means validating ourselves.
          # `-c` is a dry run against the real kernel, so a malformed ruleset
          # fails the unit instead of half-loading.
          ExecStartPre = "${pkgs.nftables}/bin/nft -c -j -f ${rulesetFile}";
          ExecStart = "${pkgs.nftables}/bin/nft -j -f ${rulesetFile}";
          ExecStop = "${pkgs.nftables}/bin/nft flush ruleset";
        };
      };
    };
}
