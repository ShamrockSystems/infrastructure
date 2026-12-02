# Internal DNS records, declarable next to the thing they name.
#
# `dns` is registered as a den class, so an aspect carries the record alongside
# the service it belongs to -- and, where the service is also public, alongside
# its Cloudflare record:
#
#   den.aspects.home-assistant-dns = {
#     dns.records."ha.lan.greencappuccino.net".a = [ "10.10.2.1" ];
#     cloudflare.resource.cloudflare_dns_record.ha = { ... };
#   };
#   den.aspects.greennet.includes = [ den.aspects.home-assistant-dns ];
#
# One `includes` places both halves: the record on greennet, which is the
# machine that answers, and the Cloudflare resource in the account's tofu stack.
#
# The class routes into `nixos` rather than being collected at flake scope, so
# everything stays inside one host's module system. Collecting it flake-side
# would mean greennet's own configuration reading a flake output that greennet
# helps produce, which is a cycle waiting to happen.
#
# The options are declared for every host even though only greennet renders
# them (modules/aspects/router/dns.nix). An aspect carrying records that is
# attached to some other machine is then merely inert, rather than an
# evaluation error a long way from the cause.
{ den, ... }:
{
  den.classes.dns = { };

  den.policies.dns-to-nixos = _: [
    (den.lib.policy.route {
      fromClass = "dns";
      intoClass = "nixos";
      path = [
        "shamrock"
        "dns"
      ];
    })
  ];

  den.schema.host.includes = [
    den.policies.dns-to-nixos

    {
      nixos =
        { lib, ... }:
        let
          recordType = lib.types.submodule {
            options = {
              a = lib.mkOption {
                type = lib.types.listOf lib.types.str;
                default = [ ];
                description = "IPv4 addresses.";
              };
              aaaa = lib.mkOption {
                type = lib.types.listOf lib.types.str;
                default = [ ];
                description = "IPv6 addresses. Prefer a ULA: a GUA from the Fios delegation changes when Fios renumbers.";
              };
              cname = lib.mkOption {
                type = lib.types.nullOr lib.types.str;
                default = null;
                description = "Canonical name. Mutually exclusive with a/aaaa, as the RFCs require.";
              };
              ttl = lib.mkOption {
                type = lib.types.int;
                default = 300;
                description = "Record TTL in seconds.";
              };
            };
          };
        in
        {
          options.shamrock.dns = {
            records = lib.mkOption {
              type = lib.types.attrsOf recordType;
              default = { };
              description = ''
                Authoritative records, keyed by fully-qualified name. The name
                must fall inside one of the zones greennet owns -- today
                lan.greencappuccino.net and lan.shamrock.systems.
              '';
            };

            overrides = lib.mkOption {
              type = lib.types.attrsOf recordType;
              default = { };
              description = ''
                Names that exist publicly but should answer differently on the
                inside, applied as a response policy zone.

                This is deliberately separate from `records`: an override is a
                lie told to local clients about someone else's zone, and it
                only takes effect for recursive answers. Use it sparingly, for
                a service that is reachable both ways and should take the short
                path from indoors.
              '';
            };
          };
        };
    }
  ];
}
