# monitoring-agent -- push host metrics and the systemd journal to the
# cluster's write-only ingest endpoint, with no inbound port opened on any
# host.
#
# Why push and not pull: a cluster VMAgent scraping hosts would need an
# inbound firewall opening on every machine, and these machines deliberately
# have none. greennet's input chain stays closed; on the hellebores etcd, the
# scheduler and the controller-manager listen on 127.0.0.1 only; dandelion0's
# LLM backends are localhost-only. So node_exporter (and anything else
# registered in `shamrock.monitoring.scrapes`) listens on loopback, vmagent
# on the host scrapes it and remote-writes to the cluster, and
# systemd-journal-upload pushes the journal the same way.
#
# The target is the VMAuth `ingest` Service in
# ../kubernetes/apps/victoria-metrics.nix, at the fixed address from IPAM
# (loadBalancers.addresses.ingest.ipv4, port 80 -> 8427). Hosts push to the
# address, not a DNS name, so pushing never depends on DNS. The endpoint is
# write-only: `/api/v1/write` goes to VMSingle and `/insert/journald/.*` to
# VLSingle; nothing else is routed.
#
# Metrics: node_exporter runs on 127.0.0.1:9100 with the systemd collector.
# vmagent scrapes it (registered as `node` in shamrock.monitoring.scrapes)
# plus every other local target another aspect registers there:
#
#   shamrock.monitoring.scrapes.<name> = {
#     port = 9101;             # required; the exporter listens on loopback
#     address = "127.0.0.1";   # default
#     path = "/metrics";       # default
#     scheme = "http";         # default
#     params = { };            # default; extra query parameters
#   };
#
# Every sample gets the external label `host=<hostname>` and `instance` is
# rewritten from 127.0.0.1:<port> to the hostname, so stock node-exporter
# dashboards (Node Exporter Full) group and filter by host out of the box.
# vmagent keeps a persistent on-disk queue under its systemd CacheDirectory
# (`/var/cache/vmagent/remote_write_tmp`, passed by the NixOS module as
# `-remoteWrite.tmpDataPath=%C/vmagent/remote_write_tmp`), capped with
# `-remoteWrite.maxDiskUsagePerURL` so a long cluster outage buffers samples
# instead of dropping them and cannot fill the disk. Memory is bounded twice:
# `-memory.allowedBytes` for vmagent's caches and a 256M systemd MemoryMax, so
# it fits comfortably on the 1 GB cloud VMs when they opt in (INFRA-15).
# vmagent's own HTTP listener is loopback-only, so it opens no port either.
#
# Journal: systemd-journal-upload posts to
# http://<ingest ipv4>:80/insert/journald (it appends `/upload`), with zstd
# compression. Upstream's unit runs it with `--save-state` and
# StateDirectory=systemd/journal-upload, so its cursor survives restarts and
# uploads resume from where they stopped after an outage; NixOS's module sets
# Restart=always and only `WantedBy=multi-user.target`, and the stop timeout
# is short, so it restarts on failure and never holds up boot or a switch.
#
# Opt-in per host: greennet, dandelion0 and the hellebores (through
# hellebore-node.nix) include this aspect now; the NUT Pis, cloud VMs and
# KubeVirt VMs are separate tickets (INFRA-16 / INFRA-15).
# `config.shamrock.monitoring.agent.enable` is exposed per host, and the
# aspect is visible on
# the den host entity (`host.hasAspect den.aspects.monitoring-agent`, like
# deploy-target in ../ci/effects.nix), so INFRA-14 can generate "host stopped
# reporting" rules from hosts.nix without forcing NixOS evaluation.
#
# The Node Exporter Full dashboard is not here yet: INFRA-7 (Grafana) has not
# landed. When it does, add it as a GrafanaDashboard with a pinned
# `pkgs.fetchurl` JSON, next to the Grafana app.
{ den, ipam, ... }:
let
  ingest = ipam.kubernetes.clusters.hellebore.loadBalancers.addresses.ingest;
  # The VMAuth Service exposes port 80 -> container 8427; journal-upload needs
  # the explicit port to keep the path (see victoria-metrics.nix).
  ingestPort = 80;
in
{
  # Declared for every host (as shamrock.dns is) so INFRA-14 can ask any
  # host's `nixosConfigurations.<h>.config.shamrock.monitoring.agent.enable`
  # whether it should be watched; only hosts including the aspect enable it.
  den.schema.host.includes = [
    {
      nixos =
        { lib, ... }:
        {
          options.shamrock.monitoring = {
            agent.enable = lib.mkEnableOption ''
              Push this host's metrics and systemd journal to the cluster's
              ingest endpoint. Inbound ports stay closed.
            '';

            scrapes = lib.mkOption {
              type = lib.types.attrsOf (
                lib.types.submodule {
                  options = {
                    address = lib.mkOption {
                      type = lib.types.str;
                      default = "127.0.0.1";
                      description = "Address the exporter listens on (loopback by default; no inbound port is opened).";
                    };
                    port = lib.mkOption {
                      type = lib.types.port;
                      description = "TCP port the exporter listens on.";
                    };
                    path = lib.mkOption {
                      type = lib.types.str;
                      default = "/metrics";
                      description = "HTTP path of the metrics endpoint.";
                    };
                    scheme = lib.mkOption {
                      type = lib.types.enum [
                        "http"
                        "https"
                      ];
                      default = "http";
                      description = "Scheme vmagent uses to scrape the exporter.";
                    };
                    params = lib.mkOption {
                      type = lib.types.attrsOf (lib.types.listOf lib.types.str);
                      default = { };
                      description = "Extra query parameters for the scrape request.";
                    };
                  };
                }
              );
              default = { };
              description = ''
                Local exporters for vmagent to scrape, keyed by job name.
                Node exporter (port 9100) is registered as `node`
                automatically; another aspect only needs to add its own
                entries here.
              '';
            };
          };
        };
    }
  ];

  den.aspects.monitoring-agent.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.monitoring;
      hostName = config.networking.hostName;
      ingestBase = "http://${ingest.ipv4}:${toString ingestPort}";
    in
    {
      config = lib.mkMerge [
        # Including the aspect is the opt-in; a host can still override it.
        { shamrock.monitoring.agent.enable = lib.mkDefault true; }

        (lib.mkIf cfg.agent.enable {
          # ── Metrics ──────────────────────────────────────────────────────
          services.prometheus.exporters.node = {
            enable = true;
            listenAddress = "127.0.0.1";
            port = 9100;
            enabledCollectors = [ "systemd" ];
            openFirewall = false;
          };

          # The node scrape goes through the same path as every other
          # target, so it gets the instance rewrite too.
          shamrock.monitoring.scrapes.node = lib.mkDefault { port = 9100; };

          services.vmagent = {
            enable = true;
            remoteWrite.url = "${ingestBase}/api/v1/write";
            checkConfig = true;
            prometheusConfig = {
              global = {
                scrape_interval = "15s";
                external_labels.host = hostName;
              };
              scrape_configs = lib.mapAttrsToList (
                name: s:
                {
                  job_name = name;
                  inherit (s) scheme;
                  metrics_path = s.path;
                  static_configs = [
                    {
                      targets = [ "${s.address}:${toString s.port}" ];
                    }
                  ];
                  relabel_configs = [
                    {
                      # Stock node-exporter dashboards key off `instance`;
                      # make it the hostname rather than 127.0.0.1:9100.
                      action = "replace";
                      target_label = "instance";
                      replacement = hostName;
                    }
                  ];
                }
                // lib.optionalAttrs (s.params != { }) { inherit (s) params; }
              ) cfg.scrapes;
            };
            extraArgs = [
              "-httpListenAddr=127.0.0.1:8429"
              "-remoteWrite.maxDiskUsagePerURL=500MB"
              "-memory.allowedBytes=128MB"
            ];
          };

          # The cloud VMs have 1 GB; keep vmagent well under that if it ever
          # misbehaves. Its scrape targets are localhost and tiny.
          systemd.services.vmagent.serviceConfig = {
            MemoryMax = "256M";
          };

          # ── Journal ──────────────────────────────────────────────────────
          services.journald.upload = {
            enable = true;
            settings.Upload = {
              URL = "${ingestBase}/insert/journald";
              Compression = "zstd";
            };
          };

          # NixOS sets Restart=always and RestartSec=3sec already; the short
          # stop timeout keeps a switch from waiting on a dead connection.
          # Upstream's --save-state keeps the cursor across outages.
          systemd.services.systemd-journal-upload = {
            serviceConfig = {
              Restart = lib.mkForce "always";
              TimeoutStopSec = "10s";
            };
          };
        })
      ];
    };
}
