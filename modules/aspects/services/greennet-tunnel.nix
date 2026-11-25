# greennet's Cloudflare tunnel: public names for greennet's own services, and
# WARP private-network routing into shamrock-internet.
#
# Why a tunnel on greennet at all: until this existed, every way in from
# outside went through dandelion0 -- its SSH tunnel, the herdr MicroVM, and so
# the agents. If dandelion0 failed to come back from a reboot, nothing remote
# was left (its NanoKVM is only reachable through herdr, which runs on it).
# greennet is the WAN, so a path through it fails only when nothing at home
# could work anyway.
#
# Two jobs, one connector:
#
#   outside  id.shamrock.systems -> Cloudflare edge -> tunnel
#                                -> http://127.0.0.1:<pocket-id>
#   WARP     enrolled device -> Cloudflare -> tunnel -> ipam.warp.targets
#
# Private-network routing needs no switch on the tunnel any more (provider v5
# has no warp_routing attribute): a cloudflared_route pointing a CIDR at the
# tunnel is what makes the connector serve WARP traffic for it. Device
# enrollment is gated by the Operator Access policy through a `warp` Access
# app, and the default device profile splits only the WARP targets into the
# tunnel, so the client leaves the rest of whatever network it is on alone --
# a hotel or a relative's 10.x LAN stays reachable, and clashes are limited to
# those few prefixes.
#
# Scope is ipam.warp.targets, everything an operator away from home needs to
# run the deploy recipes:
#   - shamrock-internet (dandelion0, hellebore*), where SSH and `just
#     build/switch` happen;
#   - greennet itself on its transit address, ssh (deploys to greennet, and
#     the jump to the Arista's out-of-band address) and DNS;
#   - Home Assistant's web UI;
#   - each Kubernetes cluster's API ClusterIP and load balancers.
# Not mgmt (NanoKVMs, BMCs), not oob, not power, not the rest of home.
# cloudflared runs on greennet itself, so its connections are greennet's
# *output*, which the forward-chain segmentation never sees. What enforces
# the scope, ports included, is the output rule in router/firewall.nix keyed
# on this unit's user -- which is why the user is static here and not
# DynamicUser as on dandelion0: nftables matches a socket's uid, and it needs
# a name that exists at load.
#
# Names: WARP's local domain fallback sends the lan.* zones to greennet's
# bind on its transit address (through the tunnel, like any other target),
# so ha.lan.greencappuccino.net and api.hellebore.lan.shamrock.systems
# resolve away from home. greennet.lan.shamrock.systems is its home address,
# which is not routed: reach greennet as 10.20.0.0.
#
# The token is created out of band (dashboard, after `just cf-apply` creates
# the tunnel) and pasted into sops, as for every other tunnel: reading it back
# through the provider would write a live credential into OpenTofu state.
{ ... }:
let
  ipam = import ../../../ipam;
  zones = import ../../../tf/cloudflare/zones.nix;
  account = import ../../../tf/cloudflare/account.nix;

  pocketIdName = "id.shamrock.systems";

  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.greennet";
in
{
  den.aspects.greennet-tunnel = {
    nixos =
      { config, pkgs, ... }:
      {
        # Static, so router/firewall.nix can match this user's sockets.
        users.users.cloudflared = {
          isSystemUser = true;
          group = "cloudflared";
          description = "greennet Cloudflare tunnel connector";
        };
        users.groups.cloudflared = { };

        sops.secrets."cloudflared/token" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          restartUnits = [ "cloudflared-greennet.service" ];
        };

        # The token goes in through the environment; as an argument it would
        # sit in /proc/*/cmdline for every user to read.
        sops.templates."cloudflared-greennet.env" = {
          content = ''
            TUNNEL_TOKEN=${config.sops.placeholder."cloudflared/token"}
          '';
          restartUnits = [ "cloudflared-greennet.service" ];
        };

        systemd.services.cloudflared-greennet = {
          description = "Cloudflare tunnel for greennet (Pocket ID, WARP routing)";
          wantedBy = [ "multi-user.target" ];
          after = [
            "network-online.target"
            "greennet-firewall.service"
          ];
          wants = [ "network-online.target" ];
          serviceConfig = {
            User = "cloudflared";
            Group = "cloudflared";
            EnvironmentFile = config.sops.templates."cloudflared-greennet.env".path;
            ExecStart = "${pkgs.cloudflared}/bin/cloudflared --no-autoupdate --metrics 127.0.0.1:0 tunnel run";
            Restart = "always";
            RestartSec = "5s";

            NoNewPrivileges = true;
            PrivateTmp = true;
            PrivateDevices = true;
            ProtectSystem = "strict";
            ProtectHome = true;
            ProtectKernelTunables = true;
            ProtectKernelModules = true;
            ProtectControlGroups = true;
            RestrictAddressFamilies = [
              "AF_INET"
              "AF_INET6"
              "AF_UNIX"
            ];
            RestrictNamespaces = true;
            LockPersonality = true;
            SystemCallArchitectures = "native";
            CapabilityBoundingSet = "";
          };
        };

        # Nothing is opened in the firewall: the tunnel dials out.
      };

    terranix = {
      resource.cloudflare_zero_trust_tunnel_cloudflared.greennet = {
        account_id = account;
        name = "greennet";
        config_src = "cloudflare";
        # No tunnel_secret: a remotely configured connector authenticates with
        # its token, and a secret here would only sit in state.
      };

      resource.cloudflare_zero_trust_tunnel_cloudflared_config.greennet = {
        account_id = account;
        tunnel_id = "\${${tunnel}.id}";
        config.ingress = [
          {
            hostname = pocketIdName;
            service = "http://127.0.0.1:${toString ipam.greennetLoopback.pocketId.port}";
          }
          # Required terminating rule; anything unmatched is not ours.
          { service = "http_status:404"; }
        ];
      };

      # A proxied tunnel CNAME -- unproxied, .cfargotunnel.com resolves to
      # nothing a client can reach.
      resource.cloudflare_dns_record.shamrock_systems_id_cname = {
        zone_id = zones."shamrock.systems";
        name = pocketIdName;
        type = "CNAME";
        content = "\${${tunnel}.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      # ---- WARP -------------------------------------------------------------

      # A route is what turns on private-network routing for a CIDR.
      # Default virtual network: there is only one private address space here.
      # The shamrock-internet route keeps its original resource name so
      # adding the others does not replace it.
      resource.cloudflare_zero_trust_tunnel_cloudflared_route = builtins.listToAttrs (
        map (t: {
          name =
            if t.name == "shamrock-internet" then
              "greennet_shamrock_internet"
            else
              "greennet_warp_${builtins.replaceStrings [ "-" ] [ "_" ] t.name}";
          value = {
            account_id = account;
            tunnel_id = "\${${tunnel}.id}";
            network = t.ipv4;
            # Cloudflare caps route comments at 100 characters (error 1115).
            comment =
              let
                c = "${t.name}: ${t.description}";
              in
              if builtins.stringLength c > 100 then builtins.substring 0 100 c else c;
          };
        }) ipam.warp.targets
      );

      # Replaces the account's whole fallback list, so Cloudflare's defaults
      # (resolved by whatever network the client is on) are restated here.
      resource.cloudflare_zero_trust_device_default_profile_local_domain_fallback.default = {
        account_id = account;
        domains =
          map (z: {
            suffix = z;
            description = "Internal zone, resolved by greennet through the tunnel";
            dns_server = [ ipam.transit.greennet ];
          }) ipam.warp.dnsZones
          ++ map (suffix: { inherit suffix; }) [
            "intranet"
            "internal"
            "private"
            "localdomain"
            "domain"
            "lan"
            "home"
            "host"
            "corp"
            "local"
            "localhost"
            "home.arpa"
            "invalid"
            "test"
          ];
      };

      # Who may enroll a WARP client. Cloudflare keeps one `warp` app per
      # account; if the dashboard already made one, `tofu import` it instead
      # of letting apply fail on the duplicate.
      resource.cloudflare_zero_trust_access_application.warp = {
        account_id = account;
        name = "Warp Login App";
        type = "warp";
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

      # Account-wide singleton. Include mode: only the WARP targets go into
      # the tunnel, everything else leaves the client's own network as usual.
      # The CIDRs come from IPAM, so the split and the routes cannot disagree.
      resource.cloudflare_zero_trust_device_default_profile.default = {
        account_id = account;
        include = map (t: {
          address = t.ipv4;
          inherit (t) description;
        }) ipam.warp.targets;
        # Not auto-connecting: this is a tool for being away, not a default.
        switch_locked = false;
        allowed_to_leave = true;
        # include and exclude are exclusive, but the provider reports exclude
        # as unknown on every plan, which also churns the computed policy_id.
        # Nothing here manages exclude, so its drift is noise.
        lifecycle.ignore_changes = [ "exclude" ];
      };

      # Account-wide singleton. Private-network routing rides Gateway's L4
      # proxy; without TCP (and UDP, for DNS-ish and mosh) it silently carries
      # nothing to the tunnel.
      resource.cloudflare_zero_trust_device_settings.account = {
        account_id = account;
        gateway_proxy_enabled = true;
        gateway_udp_proxy_enabled = true;
        # Pinned to what the account already had (cf-plan, 2026-11-21). Every
        # attribute here is optional and none is computed, so leaving one out
        # plans it to null, and the API rejects that PUT with 400 code 2024.
        # use_zt_virtual_ip gives each WARP device a CGNAT 100.96.0.0/12
        # address; the hosts on shamrock-internet see the tunnel's source
        # (greennet) either way.
        disable_for_time = 0;
        root_certificate_installation_enabled = false;
        use_zt_virtual_ip = true;
      };
    };
  };
}
