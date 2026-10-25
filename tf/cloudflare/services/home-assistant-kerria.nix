# Home Assistant at a friend's place, as ha.kerria.dev.
#
# A Pi 4B running HAOS on a network this repo knows nothing about -- no host,
# no IPAM, no internal names. So unlike modules/aspects/services/home-assistant.nix
# this is Cloudflare alone: the tunnel, its ingress, and the public record.
# mTLS in front of it is in tf/cloudflare/mtls.nix with the other zones'.
#
#   ha.kerria.dev -> Cloudflare edge -> tunnel -> http://homeassistant:80
#
# The connector is the cloudflared add-on inside HAOS, and `homeassistant` is
# the core container's name on the add-on network. Plain HTTP on purpose: that
# hop never leaves the box, and HA there has no certificate to present.
#
# The token is fetched out of band and pasted into the add-on's tunnel_token,
# for the same reason as the other tunnels: reading it through the provider's
# data source would write a live credential into OpenTofu state.
#
# HA rejects proxied requests (400) until it trusts the add-on as a proxy:
#
#   http:
#     use_x_forwarded_for: true
#     trusted_proxies: [ 172.30.33.0/24 ]
let
  zones = import ../zones.nix;
  account = import ../account.nix;

  publicName = "ha.kerria.dev";

  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.home_assistant_kerria";
in
{
  resource.cloudflare_zero_trust_tunnel_cloudflared.home_assistant_kerria = {
    account_id = account;
    name = "home-assistant-kerria";
    # Remotely configured, so the ingress below is the source of truth and the
    # add-on needs nothing but its token.
    config_src = "cloudflare";
    # tunnel_secret is deliberately unset: a remotely configured tunnel
    # authenticates its connector with a token, and setting a secret here
    # would put one in state for nothing.
  };

  resource.cloudflare_zero_trust_tunnel_cloudflared_config.home_assistant_kerria = {
    account_id = account;
    tunnel_id = "\${${tunnel}.id}";
    config.ingress = [
      {
        hostname = publicName;
        # Port 80, not HA's default 8123: this instance sets server_port.
        service = "http://homeassistant:80";
      }
      # cloudflared requires a terminating rule; without it the config is
      # rejected. Anything not matched above is not ours to serve.
      { service = "http_status:404"; }
    ];
  };

  # A tunnel CNAME has to be proxied -- an unproxied .cfargotunnel.com name
  # resolves to nothing a client can reach.
  resource.cloudflare_dns_record.kerria_dev_ha_cname = {
    zone_id = zones."kerria.dev";
    name = publicName;
    type = "CNAME";
    content = "\${${tunnel}.id}.cfargotunnel.com";
    proxied = true;
    ttl = 1;
  };
}
