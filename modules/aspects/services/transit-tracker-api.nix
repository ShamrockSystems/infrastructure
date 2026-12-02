# Transit Tracker API: the departure boards' backend, and how it is reached.
#
# This serves live NJ TRANSIT arrivals to the e-ink Transit Tracker displays.
# It is the first aspect in this repo to actually run a workload -- Home
# Assistant's aspect carries only DNS and a tunnel, because the VM it fronts is
# unmanaged -- so it is also the first to want a database, a cache, and a
# tunnel connector of its own. Each of those is argued for below rather than
# assumed.
#
# The shape of external access:
#
#   outside  transit-tracker.greencappuccino.net -> Cloudflare edge -> tunnel
#                                                -> http://127.0.0.1:3000
#
# There is no internal shortcut like Home Assistant's: the displays are not all
# on the home network, and the API has no authentication of its own, so the
# Cloudflare edge is the only front door. Note the API binds every interface --
# it takes no listen address -- so what actually keeps port 3000 private is the
# firewall, which this aspect deliberately does not open.
#
# Why this host: the feed import is the demanding part. NJ TRANSIT's bus GTFS is
# a 53MB archive that expands to ~200MB and lands two million stop_times rows,
# needing roughly 800MB of Postgres and several minutes of CPU. The 1GB micro
# instances cannot do that comfortably, and `just build` runs on the target.
#
# Why Postgres and Valkey are here rather than shared: both are strictly this
# service's private state. The database is a disposable cache of a public feed
# -- losing it costs one `transit-tracker-api-sync` run, not data -- and the
# Valkey instance holds nothing but request caches and the NJ TRANSIT token.
#
# On secrets, two mechanisms on purpose:
#
#   - The NJ TRANSIT credentials go in through systemd's LoadCredential rather
#     than this repo's usual /run/secrets path-passing. The API reads them as
#     files, and credentials land in a per-unit directory that only the service
#     can see, with no owner/mode juggling and nothing readable by other units.
#     This is the first use of LoadCredential here; it is worth it precisely
#     because these are the credentials with a hard consequence for leaking.
#   - The tunnel token goes in as an environment variable, because cloudflared
#     reads TUNNEL_TOKEN from the environment and passing it as an argument
#     would expose it in /proc to every user on the box. It is rendered by
#     sops.templates so the value never reaches the Nix store.
#
# The tunnel is remotely configured (config_src = "cloudflare"), matching Home
# Assistant's: the ingress list below is the source of truth and the connector
# needs only its token. The token is created out of band and pasted into sops,
# deliberately -- reading it back through the provider would write a live
# credential into OpenTofu state.
#
# Feed imports are never automatic. FEED_SYNC_SCHEDULE is left unset and the
# sync is a manually started unit, because re-importing two million rows is not
# something that should happen as a surprise:
#
#   systemctl start transit-tracker-api-sync
#
# After a migration that adds a column, existing rows keep the old shape until
# they are reimported, and a plain sync will skip a feed whose archive has not
# changed. Use the resync unit for that:
#
#   systemctl start transit-tracker-api-resync
#
{
  den,
  inputs,
  secrets,
  ...
}:
let
  zones = import ../../../tf/cloudflare/zones.nix;
  account = import ../../../tf/cloudflare/account.nix;

  publicName = "transit-tracker.greencappuccino.net";
  port = 3000;

  tunnel = "cloudflare_zero_trust_tunnel_cloudflared.transit_tracker";

  # Both NJ TRANSIT APIs, each pointed at the credentials systemd hands the
  # unit. The paths are relative, so the API resolves them against
  # $CREDENTIALS_DIRECTORY; no secret appears here, only the names of two files.
  #
  # Rail and bus are separate NJ TRANSIT accounts in general, but one
  # registration currently covers both, so they share a credential pair. The
  # daily login budget is tracked per account, so this stays one login each per
  # day regardless.
  njtAuth = api: {
    provider = "njtransit";
    inherit api;
    usernameFile = "njt-username";
    passwordFile = "njt-password";
  };

  feeds.feeds = {
    njtrail = {
      name = "NJ TRANSIT Rail";
      description = "New Jersey, USA";
      gtfs = {
        static = {
          url = "https://raildata.njtransit.com/api/GTFSRT/getGTFS";
          auth = njtAuth "rail";
        };
        rtTripUpdates = {
          url = "https://raildata.njtransit.com/api/GTFSRT/getTripUpdates";
          auth = njtAuth "rail";
        };
      };
    };

    njtbus = {
      name = "NJ TRANSIT Bus";
      description = "New Jersey, USA";
      gtfs = {
        # NJ TRANSIT publishes realtime for a bus only once it has left its
        # origin terminal, so a departure that has not started yet carries no
        # prediction even when the vehicle that will operate it is already
        # being tracked inbound on the same block. Route 27 towards Irvington
        # is the extreme case: zero of its trips are ever published live.
        #
        # Inference rather than measurement, so it is capped by the scheduled
        # layover and reported as predictionSource = "block".
        quirks.propagateBlockDelays = true;

        static = {
          url = "https://pcsdata.njtransit.com/api/GTFSG2/getGTFS";
          auth = njtAuth "bus";
        };
        rtTripUpdates = {
          url = "https://pcsdata.njtransit.com/api/GTFSG2/getTripUpdates";
          auth = njtAuth "bus";
        };
      };
    };
  };
in
{
  den.aspects.transit-tracker-api = {
    nixos =
      { config, pkgs, ... }:
      let
        package =
          inputs.transit-tracker-api.packages.${pkgs.stdenv.hostPlatform.system}.transit-tracker-api;

        # Peer authentication over the unix socket, so there is no database
        # password to store anywhere. NixOS's ensureDBOwnership requires the
        # database and role to share a name, which is why both are the service
        # name rather than something like "gtfs".
        databaseUrl = "postgresql:///transit-tracker?host=/run/postgresql";

        serviceEnvironment = {
          DATABASE_URL = databaseUrl;
          REDIS_URL = "redis://127.0.0.1:6379";
          # YAML is a superset of JSON, and the API takes this variable's
          # *contents* rather than a path. Emitting single-line JSON sidesteps
          # multi-line systemd Environment= entirely. Safe to put in the store:
          # the NJ TRANSIT credentials appear here only as file names.
          FEEDS_CONFIG = builtins.toJSON feeds;
          NODE_ENV = "production";
          LOG_JSON = "true";
        };

        # Shared by the server and the two one-shot units, so they cannot drift
        # apart on how they reach the database or find their credentials.
        commonServiceConfig = {
          User = "transit-tracker";
          Group = "transit-tracker";
          LoadCredential = [
            "njt-username:${config.sops.secrets."transit-tracker/njt-username".path}"
            "njt-password:${config.sops.secrets."transit-tracker/njt-password".path}"
          ];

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
          MemoryDenyWriteExecute = false; # V8 JITs.
          SystemCallArchitectures = "native";
        };
      in
      {
        users.users.transit-tracker = {
          isSystemUser = true;
          group = "transit-tracker";
        };
        users.groups.transit-tracker = { };

        sops.secrets = {
          "transit-tracker/njt-username" = {
            sopsFile = secrets + "/hosts/helianthus-oci-a1flex4-24-000.yaml";
            restartUnits = [ "transit-tracker-api.service" ];
          };
          "transit-tracker/njt-password" = {
            sopsFile = secrets + "/hosts/helianthus-oci-a1flex4-24-000.yaml";
            restartUnits = [ "transit-tracker-api.service" ];
          };
          "transit-tracker/cloudflared-token" = {
            sopsFile = secrets + "/hosts/helianthus-oci-a1flex4-24-000.yaml";
            restartUnits = [ "cloudflared-transit-tracker.service" ];
          };
        };

        # cloudflared takes its token from the environment; passing it as an
        # argument would put it in /proc/*/cmdline for every user to read.
        sops.templates."cloudflared-transit-tracker.env" = {
          content = ''
            TUNNEL_TOKEN=${config.sops.placeholder."transit-tracker/cloudflared-token"}
          '';
          restartUnits = [ "cloudflared-transit-tracker.service" ];
        };

        services.postgresql = {
          enable = true;
          ensureDatabases = [ "transit-tracker" ];
          ensureUsers = [
            {
              name = "transit-tracker";
              ensureDBOwnership = true;
              # The initial migration creates two NOLOGIN roles that its
              # row-level security policies reference. CREATEROLE covers
              # creating them; BYPASSRLS is needed because one of them carries
              # that attribute, and since PostgreSQL 16 a CREATEROLE role
              # cannot confer an attribute it does not hold itself.
              #
              # Upstream expects one privileged DATABASE_URL for both migrating
              # and serving, so this is the narrowest pair that works short of
              # a superuser. RLS is switched off by a later migration anyway,
              # and this database serves nothing but this service.
              ensureClauses = {
                createrole = true;
                bypassrls = true;
              };
            }
          ];
        };

        # Valkey rather than Redis for the licence, through the redis module --
        # nixpkgs has no services.valkey, and the two are protocol-compatible.
        # The package is set module-wide because it is not a per-server option.
        services.redis.package = pkgs.valkey;
        services.redis.servers.transit-tracker = {
          enable = true;
          bind = "127.0.0.1";
          port = 6379;
          # Pure cache: request memoisation and the NJ TRANSIT token, both of
          # which are cheap to rebuild. Persistence would buy nothing but IO.
          save = [ ];
        };

        # Migrations run as their own unit rather than as an ExecStartPre, so a
        # schema failure is legible in `systemctl status` on its own terms
        # instead of looking like the server failing to boot.
        systemd.services.transit-tracker-api-migrate = {
          description = "Transit Tracker API database migrations";
          wantedBy = [ "multi-user.target" ];
          # postgresql.target rather than postgresql.service: the role and
          # database are created by postgresql-setup.service, and the target is
          # ordered after both. Waiting only on the server races the setup and
          # fails with "role does not exist".
          after = [ "postgresql.target" ];
          requires = [ "postgresql.target" ];
          environment = serviceEnvironment;
          serviceConfig = commonServiceConfig // {
            Type = "oneshot";
            RemainAfterExit = true;
            ExecStart = "${pkgs.dbmate}/bin/dbmate --no-dump-schema --migrations-dir ${package}/lib/transit-tracker-api/db/migrations up";
          };
        };

        # The importer runs `SET LOCAL ROLE gtfs_import` to bypass row-level
        # security during COPY, so the connecting role has to be a member of
        # the roles the migration creates. Upstream connects as a superuser,
        # for which this is implicit; we do not, so it has to be granted.
        #
        # WITH SET TRUE is load-bearing on PostgreSQL 16: membership alone no
        # longer permits SET ROLE, and the grant the migration's creator gets
        # implicitly carries SET FALSE. Without it the import fails with
        # "permission denied to set role" despite the membership existing.
        #
        # Separate from the migration because the roles do not exist until that
        # has run, and idempotent so it can re-run on every activation.
        systemd.services.transit-tracker-api-db-grants = {
          description = "Transit Tracker API database role grants";
          wantedBy = [ "multi-user.target" ];
          after = [ "transit-tracker-api-migrate.service" ];
          requires = [ "transit-tracker-api-migrate.service" ];
          serviceConfig = {
            Type = "oneshot";
            RemainAfterExit = true;
            User = "postgres";
            ExecStart = ''
              ${config.services.postgresql.package}/bin/psql -d transit-tracker -c 'GRANT gtfs, gtfs_import TO "transit-tracker" WITH INHERIT TRUE, SET TRUE'
            '';
          };
        };

        systemd.services.transit-tracker-api = {
          description = "Transit Tracker API";
          wantedBy = [ "multi-user.target" ];
          after = [
            "network-online.target"
            "postgresql.target"
            "redis-transit-tracker.service"
            "transit-tracker-api-db-grants.service"
          ];
          wants = [ "network-online.target" ];
          requires = [
            "postgresql.target"
            "transit-tracker-api-db-grants.service"
          ];
          environment = serviceEnvironment;
          serviceConfig = commonServiceConfig // {
            ExecStart = "${package}/bin/transit-tracker-api-main";
            Restart = "on-failure";
            RestartSec = "5s";
          };
        };

        # Started by hand. A bus import is two million rows; it should happen
        # when someone asks for it, not on a timer nobody remembers setting.
        systemd.services.transit-tracker-api-sync = {
          description = "Import GTFS feeds for the Transit Tracker API";
          after = [
            "network-online.target"
            "transit-tracker-api-db-grants.service"
          ];
          wants = [ "network-online.target" ];
          requires = [ "transit-tracker-api-db-grants.service" ];
          environment = serviceEnvironment;
          serviceConfig = commonServiceConfig // {
            Type = "oneshot";
            ExecStart = "${package}/bin/transit-tracker-api-cli sync";
            TimeoutStartSec = "30min";
          };
        };

        # A plain sync skips a feed whose published archive has not changed, which
        # is what you want daily and exactly wrong after a schema change: adding
        # a column leaves it NULL on every existing row until they are
        # reimported. This re-imports regardless of the content hash.
        #
        #   systemctl start transit-tracker-api-resync
        #
        # Separate unit rather than a flag on the one above so that reaching for
        # it is deliberate -- it spends NJ TRANSIT API budget and several
        # minutes of CPU that a no-op sync would not.
        systemd.services.transit-tracker-api-resync = {
          description = "Reimport GTFS feeds for the Transit Tracker API, ignoring content hashes";
          after = [
            "network-online.target"
            "transit-tracker-api-db-grants.service"
          ];
          wants = [ "network-online.target" ];
          requires = [ "transit-tracker-api-db-grants.service" ];
          environment = serviceEnvironment;
          serviceConfig = commonServiceConfig // {
            Type = "oneshot";
            ExecStart = "${package}/bin/transit-tracker-api-cli sync --force";
            TimeoutStartSec = "30min";
          };
        };

        systemd.services.cloudflared-transit-tracker = {
          description = "Cloudflare tunnel for the Transit Tracker API";
          wantedBy = [ "multi-user.target" ];
          after = [
            "network-online.target"
            "transit-tracker-api.service"
          ];
          wants = [ "network-online.target" ];
          serviceConfig = {
            DynamicUser = true;
            EnvironmentFile = config.sops.templates."cloudflared-transit-tracker.env".path;
            ExecStart = "${pkgs.cloudflared}/bin/cloudflared --no-autoupdate --metrics 127.0.0.1:0 tunnel run";
            Restart = "always";
            RestartSec = "5s";

            NoNewPrivileges = true;
            PrivateTmp = true;
            PrivateDevices = true;
            ProtectSystem = "strict";
            ProtectHome = true;
            RestrictAddressFamilies = [
              "AF_INET"
              "AF_INET6"
              "AF_UNIX"
            ];
            RestrictNamespaces = true;
            LockPersonality = true;
            SystemCallArchitectures = "native";
          };
        };

        # Nothing is opened in the firewall. The API listens on loopback and is
        # reached only through the tunnel, which dials out.
      };

    terranix = {
      resource.cloudflare_zero_trust_tunnel_cloudflared.transit_tracker = {
        account_id = account;
        name = "transit-tracker";
        # Remotely configured, so the ingress below is the source of truth and
        # the connector needs no local config file -- only its token.
        config_src = "cloudflare";
        # tunnel_secret is deliberately unset: a remotely configured tunnel
        # authenticates its connector with a token, and setting a secret here
        # would put one in state for nothing.
      };

      resource.cloudflare_zero_trust_tunnel_cloudflared_config.transit_tracker = {
        account_id = account;
        tunnel_id = "\${${tunnel}.id}";
        config.ingress = [
          {
            hostname = publicName;
            # Plain HTTP over loopback on the origin host. There is no TLS to
            # verify between cloudflared and a service on the same machine, and
            # nothing else can reach that port.
            service = "http://127.0.0.1:${toString port}";
          }
          # cloudflared requires a terminating rule; without it the config is
          # rejected. Anything not matched above is not ours to serve.
          { service = "http_status:404"; }
        ];
      };

      # The public record. A tunnel CNAME has to be proxied -- an unproxied
      # .cfargotunnel.com name resolves to nothing a client can reach.
      resource.cloudflare_dns_record.greencappuccino_net_transit_tracker_cname = {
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
