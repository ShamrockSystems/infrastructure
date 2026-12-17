# Alerting for the cluster and the estate: VMAlert evaluates every VMRule,
# VMAlertmanager routes what fires to the operator's Discord channel, and an
# always-firing Watchdog feeds a dead-man's switch on a helianthus cloud VM
# (../../aspects/services/heartbeat/), so a dead cluster is noticed too.
# One Argo app, `alerting`, in namespace `monitoring` (the namespace and the
# CRDs belong to ./victoria-metrics.nix; the app retries until both exist).
#
#   VMRules (every namespace) -> VMAlert `hellebore` -- queries --> VMAuth `vmalert`
#                                   |                          /select/logsql/* -> VLSingle
#                                   |                          everything else  -> VMSingle
#                                   +-- alerts --> VMAlertmanager `hellebore` (2 replicas)
#                                   +-- recording rules, alert state --> VMSingle
#   VMAlertmanager: critical/warning -> Discord (webhook in channel 1582677013825716356)
#                   Watchdog         -> https://heartbeat.shamrock.systems/<token>
#                                       (helianthus-oci-e2-1micro-000; posts to
#                                       Discord itself when the beats stop)
#                   info/none        -> dropped (visible in Grafana)
#
# VMAlert. One replica: it is stateless (alert state is written to VMSingle
# and read back on start through remoteRead), and two would write every
# recording rule twice. `selectAllByDefault` picks up every VMRule in every
# namespace: ours in `monitoring`, the per-app ones beside them (Rook,
# NUT, etcd, node-exporter, cert-manager, OpenBao, CNPG, SMART/GPU, hosts),
# and those KubeVirt and CDI's operators create in their own namespaces.
# External label `cluster=hellebore` goes on every alert and recorded
# series, as VMAgent puts it on every scraped one.
#
# Its one datasource URL is VMAuth `vmalert`, the chart-free equivalent of
# victoria-metrics-k8s-stack's internal VMAuth: vmalert queries
# `<datasource>/api/v1/query` for MetricsQL rules and
# `<datasource>/select/logsql/stats_query` for LogsQL (`type: vlogs`)
# groups, so `/select/logsql/.*` goes to VLSingle and every other path to
# VMSingle (url_map, first match wins; not `default_url`, which vmauth
# calls without the path). Internal only: a ClusterIP Service, and it
# serves nothing VMSingle and VLSingle don't already serve in-cluster.
#
# VMAlertmanager. Two replicas spread over the nodes (PDB minAvailable 1),
# clustered by gossip on 9094, so a drain never stops notifications and a
# notification goes out once. VMAlert sends every alert to both (the notifier
# selector lists each pod). Silences and the notification log are on
# emptyDir: the peers replicate them, so only losing both pods at once
# loses silences, which is acceptable here. The config is ours alone
# (`configRawYaml`; `selectAllByDefault` stays off, so no VMAlertmanagerConfig
# or converted AlertmanagerConfig can add routes):
#   - group by alertname and namespace (a storm of one alert is one message),
#     30s group_wait, 5m group_interval, repeat after 12h;
#   - Watchdog -> `heartbeat` webhook every minute (group_interval and
#     repeat_interval 1m, send_resolved off);
#   - severity info or none -> `blackhole`; everything else -> `discord`;
#   - one inhibition: a critical alert silences the warning of the same
#     alertname for the same object (namespace, instance, host, name, PVC,
#     device, mountpoint), the pairs such as KubePersistentVolumeFillingUp
#     or CertificateExpiring.
# The two URLs are secrets, read from files at send time
# (`webhook_url_file`, `url_file`, Alertmanager v0.34.2, the operator's
# default), from two optional Secret volumes: the pods start and route
# without them, and deliveries fail (and are retried) until they appear.
#
# Secrets (the operator's one-time steps; values never enter git in clear):
#   1. Discord: in the alerts channel (ID 1582677013825716356, chosen in
#      INFRA-2), Integrations > Webhooks > New Webhook "hellebore
#      Alertmanager"; copy its URL. A second webhook, "estate heartbeat",
#      for the dead-man's switch (so revoking one leaves the other).
#   2. A heartbeat token: `openssl rand -hex 32` on the workstation.
#   3. `just secrets-edit clusters/hellebore.yaml`: add
#        monitoring/discord-webhook: <the Alertmanager webhook URL>
#        monitoring/heartbeat-url:   https://heartbeat.shamrock.systems/<token>
#   4. The heartbeat host's own secrets and tunnel: see
#      ../../aspects/services/heartbeat/heartbeat.nix.
#   5. Turn on shamrock.kubernetes.alerting.discordWebhook and
#      .heartbeatUrl in ../../aspects/hellebore-node.nix (the nodes'
#      kubernetes-bootstrap writes the Secrets monitoring/alertmanager-discord
#      and monitoring/alertmanager-heartbeat), after the heartbeat host is
#      live, or AlertmanagerFailedToSendAlerts fires for the webhook.
#
# Rules here (the others sit beside the metrics they read):
#   - kube-prometheus v0.19.0's PrometheusRules from its release
#     `manifests/` (the same release as ./grafana.nix's dashboards, whose
#     panels need these recording rules), minus the files for components we
#     don't run (Prometheus, Prometheus Operator, kube-prometheus's Grafana;
#     node-exporter and etcd live in their own aspects) and what doesn't
#     apply: the sharded-kube-state-metrics alerts (one unsharded instance),
#     `node:node_num_cpu:sum` (joins node_exporter *pods*; ours runs on the
#     hosts and pushes), and upstream's Watchdog/InfoInhibitor (ours below;
#     info is never delivered, so there is nothing to inhibit). kube-proxy
#     has no rules in v0.19.0, and the systemd control plane needs none
#     dropped: the hosts push kube-scheduler and kube-controller-manager
#     under exactly those job names (../../aspects/monitoring-hellebore.nix),
#     and etcd is its own mixin. Rewritten: job="node-exporter" -> "node"
#     (as the node-exporter rules already are), job="alertmanager-main" ->
#     our VMAlertmanager's job.
#   - VictoriaMetrics v1.158.0's and VictoriaLogs v1.56.0's own rules
#     (deployment/docker/rules), an allowlist of the actionable ones: down
#     or restarting, memory, disk running out, remote-write queues growing,
#     saturated or dropping, config reloads and rule errors. VictoriaLogs'
#     job regex gains `vlsingle` (it knows only victoria-logs, vlstorage,
#     vlselect, vlinsert and vlagent). vlagent's queue-dropping rule is left
#     out because vmagent's, which has no job filter, already covers it, as
#     its TooHighMemoryUsage covers VictoriaLogs.
#   - Watchdog, always firing, for the heartbeat.
#
# Grafana reads the Alertmanager as a datasource (./grafana.nix).
#
# Checks: `alert-rules-<cluster>` (../../ci/ci.nix) runs `vmalert -dryRun`
# (MetricsQL and LogsQL parse, templates) over every rendered VMRule, fails
# on an alerting rule without summary/description or with another severity,
# and runs `amtool check-config` on the rendered Alertmanager config.
#
# Versions (2026-12-17): operator v0.76.0 (vmalert v1.158.0 through
# the chart, Alertmanager v0.34.2), kube-prometheus v0.19.0, VictoriaMetrics
# v1.158.0 and VictoriaLogs v1.56.0 rule files.
{ secrets, ... }:
let
  namespace = "monitoring";
  discordSecret = "alertmanager-discord";
  heartbeatSecret = "alertmanager-heartbeat";
in
{
  den.aspects.alerting.k8s =
    {
      cluster,
      lib,
      pkgs,
      ...
    }:
    let
      rules = import ./_alert-rules.nix { inherit lib pkgs; };

      name = cluster.name;
      multiNode = builtins.length cluster.nodes > 1;
      vmsingle = "http://vmsingle-${name}.${namespace}.svc:8428";
      vlsingle = "http://vlsingle-${name}.${namespace}.svc:9428";
      vmauthName = "vmalert";
      vmauthPort = 8427;
      alertmanagerJob = "vmalertmanager-${name}";

      # What the operator puts on the VMAlertmanager / VMAuth pods.
      podLabels = app: instance: {
        "app.kubernetes.io/name" = app;
        "app.kubernetes.io/instance" = instance;
        "app.kubernetes.io/component" = "monitoring";
        "managed-by" = "vm-operator";
      };
      # VMAlert's notifier selector matches the VMAlertmanager by these.
      alertmanagerSelector."shamrock.systems/alertmanager" = name;

      spread =
        labels:
        lib.optionals multiNode [
          {
            maxSkew = 1;
            topologyKey = "kubernetes.io/hostname";
            whenUnsatisfiable = "DoNotSchedule";
            labelSelector.matchLabels = labels;
          }
        ];

      retry = {
        limit = 10;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };

      # ── Alertmanager config (see the header).
      secretsDir = "/etc/alertmanager-secrets";
      alertmanagerConfig = {
        route = {
          receiver = "discord";
          group_by = [
            "alertname"
            "namespace"
          ];
          group_wait = "30s";
          group_interval = "5m";
          repeat_interval = "12h";
          routes = [
            {
              matchers = [ ''alertname="Watchdog"'' ];
              receiver = "heartbeat";
              group_wait = "0s";
              group_interval = "1m";
              repeat_interval = "1m";
            }
            {
              matchers = [ ''severity=~"info|none"'' ];
              receiver = "blackhole";
            }
          ];
        };
        inhibit_rules = [
          {
            source_matchers = [ ''severity="critical"'' ];
            target_matchers = [ ''severity="warning"'' ];
            # Labels a pair's two rules share; one absent on both sides
            # counts as equal, so each alert's own identity is listed.
            equal = [
              "alertname"
              "namespace"
              "instance"
              "host"
              "name"
              "persistentvolumeclaim"
              "device"
              "mountpoint"
            ];
          }
        ];
        receivers = [
          { name = "blackhole"; }
          {
            name = "discord";
            discord_configs = [
              {
                webhook_url_file = "${secretsDir}/discord/webhook-url";
                send_resolved = true;
                title = ''[{{ .Status | toUpper }}{{ if eq .Status "firing" }}:{{ .Alerts.Firing | len }}{{ end }}] {{ .CommonLabels.alertname }}{{ with .CommonLabels.severity }} ({{ . }}){{ end }}'';
                # Summary, description (which ends with what to check
                # first), runbook and the identifying labels, per alert.
                # Discord cuts a message at 2000 characters; Alertmanager
                # truncates it for us.
                message = lib.concatStrings [
                  "{{ range .Alerts }}"
                  ''{{ if eq .Status "firing" }}**{{ .Labels.severity | toUpper }}**{{ else }}**RESOLVED**{{ end }} {{ .Annotations.summary }}''
                  "\n{{ .Annotations.description }}\n"
                  "{{ with .Annotations.runbook_url }}Runbook: <{{ . }}>\n{{ end }}"
                  "{{ range .Labels.SortedPairs }}"
                  ''{{ if or (eq .Name "namespace") (eq .Name "pod") (eq .Name "host") (eq .Name "node") (eq .Name "instance") (eq .Name "job") }}`{{ .Name }}={{ .Value }}` {{ end }}''
                  "{{ end }}\n\n"
                  "{{ end }}"
                ];
              }
            ];
          }
          {
            name = "heartbeat";
            webhook_configs = [
              {
                url_file = "${secretsDir}/heartbeat/url";
                send_resolved = false;
                max_alerts = 1;
              }
            ];
          }
        ];
      };

      # ── Rules (see the header).
      kubePrometheusVersion = "v0.19.0";
      vmVersion = "v1.158.0";
      vlVersion = "v1.56.0";
      kubePrometheus =
        file: hash:
        pkgs.fetchurl {
          url = "https://raw.githubusercontent.com/prometheus-operator/kube-prometheus/${kubePrometheusVersion}/manifests/${file}";
          inherit hash;
        };
      vmRules =
        file: hash:
        pkgs.fetchurl {
          url = "https://raw.githubusercontent.com/VictoriaMetrics/VictoriaMetrics/${vmVersion}/deployment/docker/rules/${file}";
          inherit hash;
        };
      vlRules =
        file: hash:
        pkgs.fetchurl {
          url = "https://raw.githubusercontent.com/VictoriaMetrics/VictoriaLogs/${vlVersion}/deployment/docker/rules/${file}";
          inherit hash;
        };

      kubeCheckFirst = "the runbook in runbook_url, then `kubectl describe` and the logs of the object in the labels (Grafana > Explore > VictoriaLogs).";
      vmCheckFirst = ''the component's logs (Grafana > Explore > VictoriaLogs, {kubernetes.pod_namespace="monitoring"}) and its dashboard in Grafana's VictoriaMetrics folder.'';
      nodeJob = {
        "job=\"node-exporter\"" = ''job="node"'';
      };
      vlJobs = {
        "vlagent)" = "vlagent|vlsingle)";
      };

      kubePrometheusGroups =
        rules.pinnedGroups {
          name = "kube-prometheus-control-plane";
          src = kubePrometheus "kubernetesControlPlane-prometheusRule.yaml" "sha256-pVRdq6tgwdj2PEnp2lnzvZ53No2Yq8znp49BX7nOG0M=";
          path = ".spec.groups";
          dropRules = [ "node:node_num_cpu:sum" ];
          replace = nodeJob;
          checkFirst = kubeCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "kube-prometheus-kube-state-metrics";
          src = kubePrometheus "kubeStateMetrics-prometheusRule.yaml" "sha256-CYzpADtBmQM1cUuYGqQCicN++Vl0MrCcIaUT9ZCKndE=";
          path = ".spec.groups";
          dropRules = [
            "KubeStateMetricsShardingMismatch"
            "KubeStateMetricsShardsMissing"
          ];
          checkFirst = kubeCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "kube-prometheus-general";
          src = kubePrometheus "kubePrometheus-prometheusRule.yaml" "sha256-W/RSmGK/kIlTpjMckm2aIUNaabCUYYe79A/LF+YiMcY=";
          path = ".spec.groups";
          dropRules = [
            "Watchdog"
            "InfoInhibitor"
          ];
          replace = nodeJob;
          checkFirst = kubeCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "kube-prometheus-alertmanager";
          src = kubePrometheus "alertmanager-prometheusRule.yaml" "sha256-eV8sCnMSNkwL9HzpIGUw8Ziw4nTPPCohwCEyKW+Z8uc=";
          path = ".spec.groups";
          replace."job=\"alertmanager-main\"" = ''job="${alertmanagerJob}"'';
          checkFirst = "the Alertmanager pods' logs (Grafana > Explore > VictoriaLogs, kubernetes.pod_name:vmalertmanager-*) for the failing integration: discord is the alerts channel's webhook, webhook is the heartbeat on helianthus-oci-e2-1micro-000.";
        };

      victoriaGroups =
        rules.pinnedGroups {
          name = "vm-health";
          src = vmRules "alerts-health.yml" "sha256-oWlgI70ndI5P34FGAfgfh6q9751g+LQov+JQsvhmyTc=";
          keepRules = [
            "TooManyRestarts"
            "ServiceDown"
            "TooHighMemoryUsage"
          ];
          checkFirst = vmCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "vmsingle";
          src = vmRules "alerts-single-node.yml" "sha256-qmuY3ckQMe8rbC8C8HmPczumYAGvVZP1uvNivNRfRCY=";
          keepRules = [
            "DiskRunsOutOfSpaceIn3Days"
            "DiskRunsOutOfSpace"
          ];
          checkFirst = vmCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "vmagent";
          src = vmRules "alerts-vmagent.yml" "sha256-fpIUUujfJ/HbhovP5awsqNDnP/RDQzVTqkxBM6FOVPg=";
          keepRules = [
            "PersistentQueueIsDroppingData"
            "RejectedRemoteWriteDataBlocksAreDropped"
            "TooManyRemoteWriteErrors"
            "RemoteWriteConnectionIsSaturated"
            "PersistentQueueRunsOutOfSpaceIn12Hours"
            "PersistentQueueRunsOutOfSpaceIn4Hours"
            "ConfigurationReloadFailure"
          ];
          checkFirst = vmCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "vmalert";
          src = vmRules "alerts-vmalert.yml" "sha256-lGNXfmr5e3eF9eK+jM4tLpCyZJuRit8XoRDi9XwRs98=";
          keepRules = [
            "ConfigurationReloadFailure"
            "AlertingRulesError"
            "RecordingRulesError"
            "RemoteWriteDroppingData"
            "AlertmanagerErrors"
          ];
          checkFirst = vmCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "vl-health";
          src = vlRules "alerts-health.yml" "sha256-YML71pGBGyOhpvzQ7UOsjZImY4o2az6p3lc4QFbERHc=";
          keepRules = [
            "TooManyRestarts"
            "ServiceDown"
          ];
          replace = vlJobs;
          checkFirst = vmCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "vlagent";
          src = vlRules "alerts-vlagent.yml" "sha256-ZEjQ4pl4Sqg1XI5I7rwpDMpZsUPIvJk8UBaa/L3oRFc=";
          keepRules = [
            "RejectedRemoteWriteDataBlocksAreDropped"
            "TooManyRemoteWriteErrors"
            "RemoteWriteConnectionIsSaturated"
            "PersistentQueueRunsOutOfSpaceIn12Hours"
            "PersistentQueueRunsOutOfSpaceIn4Hours"
          ];
          replace = vlJobs;
          checkFirst = vmCheckFirst;
        }
        ++ rules.pinnedGroups {
          name = "vlogs";
          src = vlRules "alerts-vlogs.yml" "sha256-yM1nKZS6vem+TGmPUhiM3u+sMaASgBcx0xE1RAbI/Zc=";
          keepRules = [ "DiskRunsOutOfSpace" ];
          checkFirst = vmCheckFirst;
        };

      watchdogGroup = {
        name = "watchdog";
        rules = [
          (rules.alert {
            name = "Watchdog";
            expr = "vector(1)";
            severity = "none";
            summary = "Always firing: the alerting pipeline's heartbeat";
            description = "VMAlert -> Alertmanager -> the heartbeat on helianthus-oci-e2-1micro-000, every minute. When the beats stop for 10 minutes the heartbeat posts to Discord itself. Check first: only if this reaches Discord as an alert, Alertmanager's Watchdog route (modules/kubernetes/apps/alerting.nix).";
          })
        ];
      };

      objects = [
        # The read-side router for VMAlert (see the header).
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMAuth";
          metadata = {
            name = vmauthName;
            inherit namespace;
          };
          spec = {
            replicaCount = if multiNode then 2 else 1;
            port = toString vmauthPort;
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "20m";
                memory = "64Mi";
              };
              limits.memory = "256Mi";
            };
            topologySpreadConstraints = spread (podLabels "vmauth" vmauthName);
            unauthorizedUserAccessSpec.url_map = [
              {
                src_paths = [ "^/select/logsql/.*$" ];
                url_prefix = vlsingle;
              }
              {
                src_paths = [ "^/.*$" ];
                url_prefix = vmsingle;
              }
            ];
          }
          // lib.optionalAttrs multiNode {
            podDisruptionBudget.minAvailable = 1;
          };
        }

        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMAlert";
          metadata = {
            inherit name namespace;
          };
          spec = {
            replicaCount = 1;
            selectAllByDefault = true;
            evaluationInterval = "30s";
            datasource.url = "http://vmauth-${vmauthName}.${namespace}.svc:${toString vmauthPort}";
            remoteWrite.url = vmsingle;
            remoteRead.url = vmsingle;
            notifiers = [
              {
                selector = {
                  namespaceSelector.matchNames = [ namespace ];
                  labelSelector.matchLabels = alertmanagerSelector;
                };
              }
            ];
            externalLabels.cluster = cluster.name;
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "50m";
                memory = "128Mi";
              };
              limits.memory = "512Mi";
            };
          };
        }

        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMAlertmanager";
          metadata = {
            inherit name namespace;
            labels = alertmanagerSelector;
          };
          spec = {
            replicaCount = if multiNode then 2 else 1;
            configRawYaml = builtins.toJSON alertmanagerConfig;
            selectAllByDefault = false;
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "10m";
                memory = "64Mi";
              };
              limits.memory = "256Mi";
            };
            topologySpreadConstraints = spread (podLabels "vmalertmanager" name);
            # Optional: Alertmanager starts and routes before the Secrets
            # exist (see the header).
            volumes = [
              {
                name = "discord";
                secret = {
                  secretName = discordSecret;
                  optional = true;
                };
              }
              {
                name = "heartbeat";
                secret = {
                  secretName = heartbeatSecret;
                  optional = true;
                };
              }
            ];
            volumeMounts = [
              {
                name = "discord";
                mountPath = "${secretsDir}/discord";
                readOnly = true;
              }
              {
                name = "heartbeat";
                mountPath = "${secretsDir}/heartbeat";
                readOnly = true;
              }
            ];
          }
          // lib.optionalAttrs multiNode {
            podDisruptionBudget.minAvailable = 1;
          };
        }

        (rules.vmRule "kube-prometheus" kubePrometheusGroups)
        (rules.vmRule "victoria-metrics" victoriaGroups)
        (rules.vmRule "watchdog" [ watchdogGroup ])
      ];
    in
    {
      applications.alerting = {
        inherit namespace;
        syncPolicy = {
          # kube-prometheus' control-plane rules are a large object.
          syncOptions.serverSideApply = true;
          inherit retry;
        };
        yamls = map builtins.toJSON objects;
      };
    };

  # ── Hosts: every node (../../aspects/hellebore-node.nix) writes the two
  # receiver Secrets from sops once they are there (see the header).
  den.aspects.alerting-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
      sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
    in
    {
      options.shamrock.kubernetes.alerting = {
        discordWebhook = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Give Alertmanager the alerts channel's Discord webhook URL from sops (`monitoring/discord-webhook` in the cluster's secrets file). Turn on once it is there.";
        };
        heartbeatUrl = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Give Alertmanager the dead-man's switch URL from sops (`monitoring/heartbeat-url` in the cluster's secrets file). Turn on once it is there and the heartbeat host is live.";
        };
      };

      config = lib.mkMerge [
        (lib.mkIf cfg.alerting.discordWebhook {
          sops.secrets."monitoring/discord-webhook" = { inherit sopsFile; };
          shamrock.kubernetes.bootstrapSecrets."${namespace}/${discordSecret}".files.webhook-url =
            config.sops.secrets."monitoring/discord-webhook".path;
        })
        (lib.mkIf cfg.alerting.heartbeatUrl {
          sops.secrets."monitoring/heartbeat-url" = { inherit sopsFile; };
          shamrock.kubernetes.bootstrapSecrets."${namespace}/${heartbeatSecret}".files.url =
            config.sops.secrets."monitoring/heartbeat-url".path;
        })
      ];
    };
}
