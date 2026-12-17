# The estate's dead-man's switch for cluster alerting, on a helianthus cloud
# VM: the hellebore cluster's Alertmanager posts its always-firing Watchdog
# here every minute (../../../kubernetes/apps/alerting.nix), and when the
# beats stop for 10 minutes this posts to the operator's Discord channel
# itself. Alerts raised inside the cluster can't report the cluster, its
# alerting pipeline, or the home's internet being down; this can.
#
#   Alertmanager (hellebore) --HTTPS POST /<token>--> heartbeat.shamrock.systems
#     -> Cloudflare -> tunnel `heartbeat` -> cloudflared on this host
#     -> heartbeat (127.0.0.1:8095) --no beat for 10 min--> Discord webhook
#
# Why here (operator's decision, 2026-12-17: "host an estate-internal dead
# man's switch on a helianthus node. Out of estate dead man's switches are
# currently out of scope"): the helianthus VMs are the estate's only
# machines outside the home, so they share none of its failure modes (power,
# the ISP, greennet, the rack). The host is helianthus-oci-e2-1micro-000: an
# idle 1 GB VM (the A1.Flex is the aarch64 builder, whose builds could
# starve it). Moving it is moving the include and its secrets file.
#
# Why a tunnel and not a public port: cloudflared dials out, so no port
# opens in the NixOS firewall or the cloud provider's (which this repo
# doesn't manage), TLS comes with it, and Cloudflare stands in front. No
# Access application: Alertmanager can't log in to one, so the 32-byte
# random token in the path is the credential, which is why the whole URL is
# a secret (sops, both ends). The receiver compares it in constant time and
# never logs a path. A Cloudflare outage stops the beats and so raises this
# alarm too; a false alarm is the safe direction for a dead-man's switch.
#
# The receiver (./_heartbeat.py) is ~200 lines of stdlib Python, tested
# end to end by the `heartbeat` flake check (./_test_heartbeat.py): beats
# within the timeout stay quiet, silence posts one CRITICAL (a reminder
# every 12 h while it lasts), the next beat posts RESOLVED. It starts with
# one timeout of grace, so a reboot of this VM doesn't page. Only a firing
# Watchdog counts as a beat. healthchecks.io's open-source server (nixpkgs
# `healthchecks`) would do the same with a Django app and a database: too
# much for a 1 GB VM and one check.
#
# If this VM itself dies, nothing here notices; the cluster does: its
# Alertmanager's webhook deliveries fail, and kube-prometheus'
# AlertmanagerFailedToSendAlerts (integration `webhook`) reaches Discord.
#
# Secrets, behind `shamrock.heartbeat.enable` (off until they exist), in
# secrets/hosts/<host>.yaml (this host and the operator only, .sops.yaml):
#   heartbeat/token            the path token (the same one that ends
#                              monitoring/heartbeat-url in the cluster's
#                              file; `openssl rand -hex 32`)
#   heartbeat/discord-webhook  a webhook in the alerts channel
#                              (1582677013825716356), e.g. "estate heartbeat"
#   cloudflared/token          the tunnel's connector token
# The operator's one-time steps:
#   1. After merge, apply the cloudflare stack (CI's tofu-apply-cloudflare,
#      or `just tofu apply cloudflare`): tunnel `heartbeat` and the CNAME.
#   2. Zero Trust > Networks > Tunnels > heartbeat > copy the connector
#      token (never read back through the provider: it would sit in state).
#   3. `just secrets-edit hosts/helianthus-oci-e2-1micro-000.yaml` (a new
#      file; .sops.yaml already has its rule) with the three keys above.
#   4. Set `shamrock.heartbeat.enable = true` in
#      ../../../hosts/helianthus-oci-e2-1micro-000/, merge, deploy; check
#      `curl -sX POST https://heartbeat.shamrock.systems/x` says 404.
#   5. Then the cluster side (alerting.nix, step 5): its first beats
#      arrive within a minute; ten minutes without them posts CRITICAL.
{ cloudflare, secrets, ... }:
let
  inherit (cloudflare) zones account;

  publicName = "heartbeat.shamrock.systems";
  port = 8095;
  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.heartbeat";
in
{
  den.aspects.heartbeat = {
    nixos =
      {
        config,
        lib,
        pkgs,
        ...
      }:
      let
        cfg = config.shamrock.heartbeat;
        sopsFile = secrets + "/hosts/${config.networking.hostName}.yaml";
        inherit (import ./_package.nix { inherit pkgs; }) heartbeat;
        credentials = "/run/credentials/heartbeat.service";
        hardening = {
          DynamicUser = true;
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
          Restart = "always";
          RestartSec = "5s";
        };
      in
      {
        options.shamrock.heartbeat.enable = lib.mkEnableOption ''
          the dead-man's switch for the cluster's Alertmanager. Needs
          heartbeat/token, heartbeat/discord-webhook and cloudflared/token
          in this host's sops file; turn on once they are there
        '';

        config = lib.mkIf cfg.enable {
          sops.secrets = {
            "heartbeat/token" = {
              inherit sopsFile;
              restartUnits = [ "heartbeat.service" ];
            };
            "heartbeat/discord-webhook" = {
              inherit sopsFile;
              restartUnits = [ "heartbeat.service" ];
            };
            "cloudflared/token" = {
              inherit sopsFile;
              restartUnits = [ "cloudflared-heartbeat.service" ];
            };
          };

          # The token goes in through the environment; as an argument it
          # would sit in /proc/*/cmdline for every user to read.
          sops.templates."cloudflared-heartbeat.env" = {
            content = ''
              TUNNEL_TOKEN=${config.sops.placeholder."cloudflared/token"}
            '';
            restartUnits = [ "cloudflared-heartbeat.service" ];
          };

          systemd.services.heartbeat = {
            description = "Dead-man's switch for the hellebore cluster's Alertmanager";
            wantedBy = [ "multi-user.target" ];
            after = [ "network-online.target" ];
            wants = [ "network-online.target" ];
            environment = {
              HEARTBEAT_LISTEN = "127.0.0.1:${toString port}";
              HEARTBEAT_TOKEN_FILE = "${credentials}/token";
              HEARTBEAT_DISCORD_FILE = "${credentials}/discord-webhook";
              HEARTBEAT_TIMEOUT = "600";
              HEARTBEAT_REPEAT = "43200";
            };
            serviceConfig = hardening // {
              ExecStart = "${heartbeat}/bin/heartbeat";
              LoadCredential = [
                "token:${config.sops.secrets."heartbeat/token".path}"
                "discord-webhook:${config.sops.secrets."heartbeat/discord-webhook".path}"
              ];
              MemoryMax = "96M";
            };
          };

          systemd.services.cloudflared-heartbeat = {
            description = "Cloudflare tunnel for the heartbeat";
            wantedBy = [ "multi-user.target" ];
            after = [ "network-online.target" ];
            wants = [ "network-online.target" ];
            serviceConfig = hardening // {
              EnvironmentFile = config.sops.templates."cloudflared-heartbeat.env".path;
              ExecStart = "${pkgs.cloudflared}/bin/cloudflared --no-autoupdate --metrics 127.0.0.1:0 tunnel run";
              MemoryMax = "192M";
            };
          };

          # Nothing is opened in the firewall: the tunnel dials out and the
          # receiver listens on loopback.
        };
      };

    cloudflare = {
      resource.cloudflare_zero_trust_tunnel_cloudflared.heartbeat = {
        account_id = account;
        name = "heartbeat";
        # Remotely configured: the ingress below is the source of truth and
        # the connector needs only its token. No tunnel_secret: it would
        # only sit in state.
        config_src = "cloudflare";
      };

      resource.cloudflare_zero_trust_tunnel_cloudflared_config.heartbeat = {
        account_id = account;
        tunnel_id = "\${${tunnel}.id}";
        config.ingress = [
          {
            hostname = publicName;
            service = "http://127.0.0.1:${toString port}";
          }
          # The terminating rule cloudflared requires.
          { service = "http_status:404"; }
        ];
      };

      # A tunnel CNAME has to be proxied.
      resource.cloudflare_dns_record.shamrock_systems_heartbeat_cname = {
        zone_id = zones."shamrock.systems";
        name = publicName;
        type = "CNAME";
        content = "\${${tunnel}.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };
    };
  };
}
