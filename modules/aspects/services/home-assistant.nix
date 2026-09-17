# Home Assistant: its names, and how it is reached from outside.
#
# The VM itself is not managed by this repo -- it is HAOS, which updates itself
# and is looked after with backups. What is managed here is everything around
# it, and this file is the whole of that: the internal records greennet serves,
# the tunnel that fronts it publicly, and the public record pointing at the
# tunnel. One aspect, three classes' worth of consequence.
#
# The shape of external access:
#
#   outside  ha.greencappuccino.net -> Cloudflare edge -> tunnel
#                                   -> https://ha.lan.greencappuccino.net:443
#   inside   ha.greencappuccino.net -> 10.10.2.1 directly, via the RPZ below
#
# So the tunnel is for people off the network, and anyone at home takes the
# short path without traversing Cloudflare. The origin is addressed by its
# lan.* name rather than by address, which is what lets TLS verification stay
# on: the certificate HA presents is valid for that name.
#
# The connector itself runs as an add-on inside HAOS, not here. Its token is
# fetched out of band and pasted in, deliberately: reading it through the
# provider's data source would write a live credential into OpenTofu state.
{ den, ... }:
let
  ipam = import ../../../ipam;
  zones = import ../../../tf/cloudflare/zones.nix;
  account = import ../../../tf/cloudflare/account.nix;

  home = ipam.networks.home;
  ha = ipam.reservationByName home "home-assistant";

  # Derived from the MAC the lease is keyed on, so the address cannot drift
  # from the reservation. Valid because the VM is set to EUI-64 address
  # generation; see ipam/default.nix.
  haUla = ipam.ulaOf home ha;

  addresses = {
    a = [ ha.ipAddress ];
    aaaa = [ haUla ];
  };

  publicName = "ha.greencappuccino.net";
  originName = "ha.lan.greencappuccino.net";

  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.home_assistant";
in
{
  den.aspects.home-assistant-dns = {
    dns = {
      # The internal name, in a zone that exists nowhere but here. This is also
      # the tunnel's origin, so it has to resolve on the HA box itself -- which
      # it does, because HA now takes its resolver from greennet over DHCP.
      records.${originName} = addresses;

      # The public name, answered locally. greencappuccino.net stays
      # Cloudflare's zone; this rewrites exactly one name inside it for clients
      # asking greennet, so home traffic skips the round trip to the edge.
      overrides.${publicName} = addresses;
    };

    terranix = {
      resource.cloudflare_zero_trust_tunnel_cloudflared.home_assistant = {
        account_id = account;
        name = "home-assistant";
        # Remotely configured, so the ingress rules below are the source of
        # truth and the connector needs no local config file -- only its token.
        config_src = "cloudflare";
        # tunnel_secret is deliberately unset. A remotely configured tunnel
        # authenticates its connector with a token, and setting a secret here
        # would put one in state for nothing.
      };

      resource.cloudflare_zero_trust_tunnel_cloudflared_config.home_assistant = {
        account_id = account;
        tunnel_id = "\${${tunnel}.id}";
        config.ingress = [
          {
            hostname = publicName;
            service = "https://${originName}:443";
            origin_request = {
              # TLS verification on. HA presents a certificate valid for the
              # origin name -- verified against the public trust store -- so
              # there is no reason to disable this, and disabling it would let
              # anything on the LAN impersonate the origin.
              no_tls_verify = false;
            };
          }
          # cloudflared requires a terminating rule; without it the config is
          # rejected. Anything not matched above is not ours to serve.
          { service = "http_status:404"; }
        ];
      };

      # The public record. A tunnel CNAME has to be proxied -- an unproxied
      # .cfargotunnel.com name resolves to nothing a client can reach.
      resource.cloudflare_dns_record.greencappuccino_net_ha_cname = {
        zone_id = zones."greencappuccino.net";
        name = publicName;
        type = "CNAME";
        content = "\${${tunnel}.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };
    };
  };
}
