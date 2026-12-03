# greennet as the estate's DNS server: authoritative for internal names,
# recursive for everything else.
#
# bind rather than CoreDNS because of one feature: a response policy zone.
# greencappuccino.net and shamrock.systems are real zones served from
# Cloudflare, and taking local authority over either of them in full would mean
# every public record had to be mirrored here or it would vanish for anyone
# indoors -- MX, SPF, ACME challenges and all. So bind owns only the lan.*
# subzones, which exist nowhere else, and an RPZ rewrites the handful of public
# names that should take the short path from inside. Anything unknown still
# resolves the ordinary way. CoreDNS has no RPZ equivalent.
#
# The NixOS module also runs `named-checkconf -z` during the build, so a
# malformed zone fails `nix build` instead of the router.
#
# Two sharp edges, both handled below:
#
#   systemd-resolved is already running here, because systemd.network.enable
#   defaults it on. It holds 127.0.0.53:53. bind therefore listens on named
#   addresses rather than the default "any", which also makes it structurally
#   impossible to answer on the WAN.
#
#   Recursion leaves over IPv4. The firewall drops ULA-sourced traffic headed
#   for the WAN, so a v6 forwarder would time out rather than fail loudly.
{ ipam, ... }:
{
  den.aspects.router-dns.nixos =
    {
      config,
      lib,
      pkgs,
      ...
    }:
    let
      home = ipam.networks.home;
      mgmt = ipam.networks.shamrock-mgmt;
      oob = ipam.networks.shamrock-oob;

      cfg = config.shamrock.dns;

      # Zones greennet is authoritative for. Deliberately subzones: they exist
      # only here, so there is no public counterpart to shadow.
      zoneNames = [
        "lan.greencappuccino.net"
        "lan.shamrock.systems"
      ];

      # Serial from the record set rather than a date, so an unchanged config
      # redeploys to an identical file. Nine digits keeps it inside the uint32
      # a serial has to fit in.
      serialOf =
        records:
        let
          h = builtins.hashString "sha256" (builtins.toJSON records);
          isDigit = c: builtins.elem c (lib.stringToCharacters "0123456789");
          digits = builtins.filter isDigit (lib.stringToCharacters h);
        in
        lib.concatStrings (lib.take 9 (digits ++ lib.stringToCharacters "000000000"));

      rrsFor =
        name: r:
        lib.optional (r.cname != null) "${name}. ${toString r.ttl} IN CNAME ${r.cname}."
        ++ map (v: "${name}. ${toString r.ttl} IN A ${v}") r.a
        ++ map (v: "${name}. ${toString r.ttl} IN AAAA ${v}") r.aaaa;

      recordsIn =
        zone: lib.filterAttrs (name: _: name == zone || lib.hasSuffix ".${zone}" name) cfg.records;

      mkZoneFile =
        zone:
        let
          mine = recordsIn zone;
        in
        pkgs.writeText "db.${zone}" ''
          ; Generated from shamrock.dns.records -- do not edit on the host.
          $TTL 300
          @ IN SOA ns.${zone}. hostmaster.${zone}. (
                ${serialOf mine} ; serial
                3600             ; refresh
                600              ; retry
                604800           ; expire
                300 )            ; negative TTL
          @  IN NS   ns.${zone}.
          ns IN A    ${home.gateway}
          ns IN AAAA ${home.ulaGateway}

          ${lib.concatStringsSep "\n" (lib.flatten (lib.mapAttrsToList rrsFor mine))}
        '';

      # RPZ owner names are written *relative* to the policy zone -- an
      # absolute "ha.greencappuccino.net." would be out-of-zone data and get
      # dropped with a warning. Relative, it becomes
      # ha.greencappuccino.net.rpz.local, which is what bind matches against.
      #
      # A wildcard override also matches `_acme-challenge.<name>`, the TXT
      # record a DNS-01 challenge for <name> and its wildcard is published
      # at, and answers it with the override's A/AAAA instead. cert-manager
      # checks propagation through 1.1.1.1, but in the ambient mesh ztunnel
      # captures every port-53 query and resolves it through CoreDNS and
      # this bind, so it never saw its own record and the s3.shamrock.systems
      # certificate hung (2026-12-03). Each wildcard therefore gets a
      # passthru for that one label: the more specific name wins over the
      # wildcard in RPZ, and passthru means "resolve it the ordinary way".
      rpzRrsFor =
        name: r:
        lib.optional (r.cname != null) "${name} ${toString r.ttl} IN CNAME ${r.cname}."
        ++ map (v: "${name} ${toString r.ttl} IN A ${v}") r.a
        ++ map (v: "${name} ${toString r.ttl} IN AAAA ${v}") r.aaaa
        ++ lib.optional (lib.hasPrefix "*." name) "_acme-challenge.${lib.removePrefix "*." name} ${toString r.ttl} IN CNAME rpz-passthru.";

      # The RPZ. Names here are answered from the policy zone before the
      # recursive lookup happens; everything else falls through untouched.
      rpzFile = pkgs.writeText "db.rpz.local" ''
        ; Local answers for names that also exist publicly.
        ; Generated from shamrock.dns.overrides -- do not edit on the host.
        $TTL 300
        @ IN SOA localhost. hostmaster.rpz.local. (
              ${serialOf cfg.overrides} ; serial
              3600 600 604800 300 )
        ; localhost. so the zone needs no glue for its own nameserver -- this
        ; NS is never followed, the zone is policy data and never delegated.
        @ IN NS localhost.

        ${lib.concatStringsSep "\n" (lib.flatten (lib.mapAttrsToList rpzRrsFor cfg.overrides))}
      '';

      # Who may ask. Everything greennet terminates, plus the networks behind
      # the Arista, which reach us across the transit link.
      internalAcl =
        map (n: n.ipv4) (builtins.attrValues ipam.networks)
        ++ map (n: n.ula) (builtins.attrValues ipam.networks)
        ++ [
          ipam.transit.ipv4
          ipam.transit.ula
          "127.0.0.0/8"
          "::1/128"
        ];
    in
    {
      # greennet names itself. Declared through the same option as everything
      # else rather than merged in behind it, so it picks up the same defaults
      # and is visible to anyone inspecting the config.
      shamrock.dns.records."greennet.lan.shamrock.systems" = {
        a = [ home.gateway ];
        aaaa = [ home.ulaGateway ];
      };

      # bind owns :53 on the LAN addresses; resolved keeps its stub on
      # 127.0.0.53 for greennet's own lookups. They do not overlap, so unlike
      # the timesyncd/chrony fight in ntp.nix nothing has to be forced off.
      services.resolved.enable = lib.mkDefault true;

      services.bind = {
        enable = true;

        # Named addresses, never "any" -- see the header.
        listenOn = [
          "127.0.0.1"
          home.gateway
          mgmt.gateway
          oob.gateway
          ipam.transit.greennet
        ];
        listenOnIpv6 = [
          "::1"
          home.ulaGateway
          mgmt.ulaGateway
          oob.ulaGateway
          ipam.transit.ulaGreennet
        ];

        # Recursion, for internal clients only.
        cacheNetworks = internalAcl;

        # Cloudflare only. The public zones are authoritative on Cloudflare, so
        # resolving through Cloudflare's own resolver means a record we just
        # applied and a record we observe are the same operator's view of it,
        # rather than racing a second cache.
        #
        # Both families. greennet sources WAN-bound v6 from a GUA out of the
        # Fios delegation -- verified reachable -- so the ULA egress drop in
        # the firewall does not apply here: that rule is in the forward chain
        # and governs traffic routed *through* greennet, which is what keeps
        # the isolated networks isolated. Locally originated queries take the
        # output chain, which accepts.
        forwarders = [
          "1.1.1.1"
          "1.0.0.1"
          "2606:4700:4700::1111"
          "2606:4700:4700::1001"
        ];
        forward = "first";

        # These land inside options{}.
        extraOptions = ''
          minimal-responses yes;
          # Consult the policy zone before recursing. qname-wait-recurse no
          # means a local override answers without first asking upstream.
          response-policy { zone "rpz.local"; } qname-wait-recurse no;
        '';

        # The policy zone itself, at top level -- `zone` is not an options
        # statement. Never answered directly, only consulted by the
        # response-policy above.
        extraConfig = ''
          zone "rpz.local" {
            type master;
            file "${rpzFile}";
            allow-query { none; };
          };
        '';

        zones = lib.listToAttrs (
          map (zone: {
            name = zone;
            value = {
              master = true;
              file = mkZoneFile zone;
              allowQuery = internalAcl;
            };
          }) zoneNames
        );
      };

      # ztp.nix already sets the v4 counterpart for nginx. bind listens on the
      # ULAs too, and hits the same problem: the address may not exist yet when
      # the unit starts, or may vanish and return when a link flaps.
      boot.kernel.sysctl."net.ipv6.ip_nonlocal_bind" = 1;

      # Same ordering care Kea takes: the addresses bind binds to only exist
      # once networkd has configured the links.
      systemd.services.bind = {
        after = [ "systemd-networkd.service" ];
        wants = [ "systemd-networkd.service" ];
      };
    };
}
