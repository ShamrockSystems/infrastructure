# Home Assistant at a friend's place, as ha.kerria.dev.
#
# A Pi 4B running HAOS on a network this repo knows nothing about -- no host,
# no IPAM, no internal names. So unlike modules/aspects/services/home-assistant.nix
# this is Cloudflare alone: the tunnel, its ingress, and the public record.
# mTLS in front of it is in tf/cloudflare/mtls.nix with the other zones'.
#
#   ha.kerria.dev     -> Cloudflare edge -> tunnel -> http://homeassistant:80
#   ha-ssh.kerria.dev -> Cloudflare edge -> Access -> tunnel
#                                        -> ssh://homeassistant:22222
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
#
# SSH goes to the HAOS *host* shell (dropbear on 22222, root on the OS
# itself), not to an add-on. The core container uses host networking, and the
# Supervisor resolves `homeassistant` to the hassio bridge gateway, which is
# the host, so the same name reaches the host's port. It answers only once
# developer SSH is enabled on the box: authorized_keys on a USB stick labelled
# CONFIG, then `ha os import` (or a reboot). Access is the front door, as for
# dandelion0: only the operator's identity gets a session. Clients connect
# with
#
#   Host ha-ssh.kerria.dev
#     User root
#     ProxyCommand cloudflared access ssh --hostname %h
#
# No mTLS here: protectedHosts in tf/cloudflare/mtls.nix names ha.kerria.dev
# alone, and `cloudflared access ssh` would not present a client certificate.
let
  zones = import ../zones.nix;
  account = import ../account.nix;

  publicName = "ha.kerria.dev";
  sshName = "ha-ssh.kerria.dev";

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
      {
        hostname = sshName;
        service = "ssh://homeassistant:22222";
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

  resource.cloudflare_dns_record.kerria_dev_ha_ssh_cname = {
    zone_id = zones."kerria.dev";
    name = sshName;
    type = "CNAME";
    content = "\${${tunnel}.id}.cfargotunnel.com";
    proxied = true;
    ttl = 1;
  };

  # The operator policy is declared beside dandelion0's SSH app
  # (modules/aspects/dandelion0.nix). It is one stack, so it is reused here.
  resource.cloudflare_zero_trust_access_application.home_assistant_kerria_ssh = {
    account_id = account;
    name = "ha.kerria.dev host SSH";
    type = "self_hosted";
    domain = sshName;
    session_duration = "24h";
    # Pocket ID is the only IdP (tf/cloudflare/idps.nix): skip the picker.
    allowed_idps = [ "\${cloudflare_zero_trust_access_identity_provider.idp_pocket_id.id}" ];
    auto_redirect_to_identity = true;
    policies = [
      {
        id = "\${cloudflare_zero_trust_access_policy.operator.id}";
        precedence = 1;
      }
    ];
  };
}
