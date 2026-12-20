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
#     bearerTokenFile = null;  # default; e.g. a systemd credential path
#     tls = {                  # default; HTTPS client auth
#       caFile = null;
#       certFile = null;
#       keyFile = null;
#       serverName = null;
#       insecureSkipVerify = false;
#     };
#   };
#
# Every sample gets the external label `host=<hostname>` and `instance` is
# rewritten from 127.0.0.1:<port> to the hostname, so stock node-exporter
# dashboards (Node Exporter Full) group and filter by host out of the box.
# Secrets (bearer tokens, client keys) are passed to vmagent through systemd
# LoadCredential= and referenced by their /run/credentials/vmagent.service/
# path, never copied into the Nix store or a config file.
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
# hellebore-node.nix), and the KubeVirt VMs nixbot, vm-canary and herdr
# (INFRA-15). herdr sets `agent.journal = false` (metrics only: agent
# sessions may log prompt text). The NUT Pis and cloud VMs are a separate
# ticket (INFRA-16).
# `config.shamrock.monitoring.agent.enable` is exposed per host, and the
# aspect is visible on
# the den host entity (`host.hasAspect den.aspects.monitoring-agent`, like
# deploy-target in ../ci/effects.nix), so the "host stopped reporting" rules
# below are generated from hosts.nix without forcing NixOS evaluation.
#
# The Node Exporter Full dashboard and kube-prometheus v0.19.0's
# node-exporter alert rules are a cluster (k8s) aspect in this file,
# monitoring-agent-dashboards, included by kubernetes/hellebore.nix. The
# rules' job="node-exporter" selector is rewritten to this agent's job `node`.
# NodeMemoryHighUtilization (above 90% for 15 minutes) leaves out the hosts in
# `memoryUtilizationExempt`: dandelion0 holds its inference models in RAM and
# runs at 92-93% by design (Strata ~90 GB plus Qwen4 ~22 GB of 125 GB,
# 2026-12-20), so the rule always fired there. Its replacement, alerting on
# real pressure (low available memory, sustained swapping, OOM kills), is in
# ./monitoring-dandelion0.nix.
#
# Beside them, `HostStoppedReporting`: one rule per host that includes this
# aspect (`hasAspect`, so no NixOS evaluation), firing when none of its
# `up{job="node"}` samples arrived for 10 minutes. Pushing means the
# cluster has no `up == 0` of its own for a host that is gone; absence is
# the only signal, and absent_over_time needs the host named, hence one rule
# each. A host that includes the aspect is covered with no change here.
{
  config,
  den,
  ipam,
  ...
}:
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

            agent.journal = lib.mkOption {
              type = lib.types.bool;
              default = true;
              description = ''
                Push this host's systemd journal to VictoriaLogs while
                `agent.enable` is on. Turn off where journal lines may
                contain sensitive text (herdr: agent sessions may log prompt
                text; metrics only).
              '';
            };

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
                    bearerTokenFile = lib.mkOption {
                      type = lib.types.nullOr lib.types.str;
                      default = null;
                      description = ''
                        File containing a bearer token for the scrape. Use a
                        systemd credential path (e.g.
                        /run/credentials/vmagent.service/<id>), never a
                        Nix store path.
                      '';
                    };
                    tls = lib.mkOption {
                      type = lib.types.submodule {
                        options = {
                          caFile = lib.mkOption {
                            type = lib.types.nullOr lib.types.str;
                            default = null;
                            description = "CA certificate file to verify the exporter's certificate.";
                          };
                          certFile = lib.mkOption {
                            type = lib.types.nullOr lib.types.str;
                            default = null;
                            description = "Client certificate file for mutual TLS.";
                          };
                          keyFile = lib.mkOption {
                            type = lib.types.nullOr lib.types.str;
                            default = null;
                            description = "Client private key file for mutual TLS.";
                          };
                          serverName = lib.mkOption {
                            type = lib.types.nullOr lib.types.str;
                            default = null;
                            description = "Server name to verify in the certificate (defaults to the target address).";
                          };
                          insecureSkipVerify = lib.mkOption {
                            type = lib.types.bool;
                            default = false;
                            description = "Skip TLS certificate verification (prefer caFile).";
                          };
                        };
                      };
                      default = { };
                      description = "TLS client settings for HTTPS scrapes.";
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
                let
                  tlsConfig = lib.filterAttrs (_: v: v != null && v != false) {
                    ca_file = s.tls.caFile;
                    cert_file = s.tls.certFile;
                    key_file = s.tls.keyFile;
                    server_name = s.tls.serverName;
                    insecure_skip_verify = if s.tls.insecureSkipVerify then true else null;
                  };
                in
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
                // lib.optionalAttrs (s.bearerTokenFile != null) {
                  bearer_token_file = s.bearerTokenFile;
                }
                // lib.optionalAttrs (tlsConfig != { }) {
                  tls_config = tlsConfig;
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

          # The VMs have as little as 1 GB; keep vmagent well under that if
          # it ever misbehaves. Its scrape targets are localhost and tiny.
          systemd.services.vmagent.serviceConfig = {
            MemoryMax = "256M";
          };
        })

        (lib.mkIf (cfg.agent.enable && cfg.agent.journal) {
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

  den.aspects.monitoring-agent-dashboards.k8s =
    { lib, pkgs, ... }:
    let
      mkDashboard = import ../kubernetes/apps/_grafana-dashboard.nix { inherit pkgs; };
      rules = import ../kubernetes/apps/_alert-rules.nix { inherit lib pkgs; };

      # Every host that pushes (see the header).
      reportingHosts = lib.attrNames (
        lib.filterAttrs (_: h: h.hasAspect config.den.aspects.monitoring-agent) (
          (config.den.hosts.x86_64-linux or { }) // (config.den.hosts.aarch64-linux or { })
        )
      );
      hostsVmRule = rules.vmRule "hosts" [
        {
          name = "hosts";
          rules = map (
            host:
            rules.alert {
              name = "HostStoppedReporting";
              expr = ''absent_over_time(up{job="node",host="${host}"}[10m])'';
              for = "2m";
              severity = "critical";
              # One rule per host in one group: without the label every
              # host's alert has the same label set and Alertmanager treats
              # them as one.
              labels.host = host;
              summary = "${host} has sent no metrics for 10 minutes";
              description = "No up{job=\"node\"} sample from ${host} reached VMSingle in 10 minutes: the host is down or off the network, or its vmagent stopped, or it cannot reach the ingest endpoint (${ingest.ipv4}). If several hosts fire at once, suspect the ingest VMAuth or VMSingle instead. Check first: `ssh ${host} systemctl status vmagent` (and its journal), then the vmauth-ingest pods.";
            }
          ) reportingHosts;
        }
      ];

      # kube-prometheus v0.19.0's node-exporter rules, rewritten from its
      # job="node-exporter" to this agent's job `node`.
      #
      # Hosts whose memory is meant to be nearly full (see the header);
      # each has its own memory-pressure rules instead.
      memoryUtilizationExempt = [ "dandelion0" ];
      exemptSelector = ''host!~"${lib.concatStringsSep "|" memoryUtilizationExempt}"'';
      nodeExporterRuleSource = pkgs.fetchurl {
        url = "https://raw.githubusercontent.com/prometheus-operator/kube-prometheus/v0.19.0/manifests/nodeExporter-prometheusRule.yaml";
        hash = "sha256-rhYFdb0zpNFygRgMrwzN1ROVembLeQ8lYn/x3REKmio=";
      };
      nodeExporterGroups = lib.importJSON (
        pkgs.runCommand "node-exporter-rules.json"
          {
            nativeBuildInputs = [
              pkgs.yq-go
              pkgs.jq
            ];
          }
          ''
            yq --output-format=json '.spec.groups' ${nodeExporterRuleSource} \
              | jq 'walk(if type == "string" then gsub("job=\"node-exporter\""; "job=\"node\"") else . end)' \
              | jq --arg sel ${lib.escapeShellArg exemptSelector} '
                  map(.rules |= map(
                    if .alert == "NodeMemoryHighUtilization"
                    then .expr |= gsub("job=\"node\""; "job=\"node\",\($sel)")
                    else . end))' > $out
            # The exemption must land: an upstream rename fails the build.
            jq -e --arg sel ${lib.escapeShellArg exemptSelector} '
              [.[].rules[] | select(.alert == "NodeMemoryHighUtilization")
                | .expr | contains($sel)] | length > 0 and all
            ' $out > /dev/null
          ''
      );
      nodeExporterVmRule = {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMRule";
        metadata = {
          name = "node-exporter";
          namespace = "monitoring";
        };
        spec.groups = rules.withCheckFirst "the host in `instance` (`ssh <host>`): `df -h`, `systemctl --failed`, the journal (Grafana > Explore > VictoriaLogs), and Node Exporter Full in Grafana's Hosts folder." nodeExporterGroups;
      };
    in
    {
      applications.host-metrics = {
        namespace = "monitoring";
        syncPolicy = {
          syncOptions.serverSideApply = true;
          retry = {
            limit = 10;
            backoff = {
              duration = "30s";
              factor = 2;
              maxDuration = "10m";
            };
          };
        };
        yamls = [
          (builtins.toJSON (mkDashboard {
            name = "node-exporter";
            folder = "Hosts";
            url = "https://grafana.com/api/dashboards/1860/revisions/46/download";
            hash = "sha256-5Y3cXcU11MkB+U2pZIvD49Wue2946Y4YW86LKJlhzqM=";
          }))
          (builtins.toJSON nodeExporterVmRule)
          (builtins.toJSON hostsVmRule)
        ];
      };
    };
}
