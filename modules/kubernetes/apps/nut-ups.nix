# NUT UPS metrics for the rack and office UPSes: DRuggeri's nut_exporter
# (nixpkgs `prometheus-nut-exporter`, 3.2.5) as a Deployment in namespace
# `monitoring`, a VMStaticScrape with one target per NUT node, a VMRule, and
# a GrafanaDashboard. They are the Argo app `nut-ups`; the namespace belongs
# to `victoria-metrics-operator` (./victoria-metrics.nix), and the dashboard
# CRD to `grafana-operator` (./grafana.nix, INFRA-7).
#
# The exporter runs in multi-target mode: one pod, and vmagent asks it for
# one UPS per scrape via `/ups_metrics?server=<node>&ups=<name>` (the
# exporter README's query-string mode). The VMStaticScrape below has one
# targetEndpoint per NUT node (so each carries its own `ups` and `host`
# labels and its shamrock-power address) and uses probe-style relabeling:
#   __address__ -> __param_server, ups -> __param_ups,
#   host -> instance, then __address__ = nut-exporter.monitoring.svc:9199.
# The exporter therefore needs no per-UPS configuration and no reload: a new
# NUT node is its IPAM entry plus the host's `ups.name` in modules/hosts.nix,
# and nothing here changes.
#
# Targets come from `ipam.networks.shamrock-power` (`members` on VLAN 62 and
# `peers` on wg-power) joined with each den host's `ups.name`
# (modules/hosts.nix). The lookup throws on an IPAM node without a host or a
# host without `ups.name`, so a typo fails evaluation rather than quietly
# dropping a UPS.
#
# No firewall change is needed (checked in
# modules/aspects/router/firewall.nix, 2026-12-17): greennet's forward chain
# accepts `iifname transit.interface`, `oifname` power62 or wg-power,
# `ip.saddr` in `serverV4` (`ipam.routedNetworks`: shamrock-internet,
# shamrock-cluster, shamrock-storage), and `tcp.dport 3493`. The exporter
# pods run on the hellebore nodes and leave the cluster masqueraded to their
# node's VLAN-30 (shamrock-internet) address, which is in that set; the NUT
# Pis listen on tcp/3493 on their shamrock-power address (nut-node.nix).
# Replies pass as established, and nothing about the power network's
# isolation changes.
#
# No NUT login is needed: upsd serves read-only variables (`LIST VAR`, what
# nut_exporter's go.nut client uses) without LOGIN; only commands flagged
# FLAG_USER (SET VAR, INSTCMD, etc.) require authentication. The exporter
# README says "Default configs usually permit reading variables without
# authentication", and NUT's protocol docs/upsd netcmds list `LIST VAR`
# outside the login-required commands (upstream issue #3411 asks for an
# option to require login for reads, which confirms it is not the default).
# nut-node.nix therefore gains no `monitoring` user; its users are upsmon's
# local primary/secondary and Home Assistant. If read access is ever
# hardened, the exporter supports username/password query parameters and a
# read-only `monitoring` user can be added then.
#
# Dashboard: DRuggeri/nut_exporter v3.2.5's own `dashboard/dashboard.json`,
# pinned with pkgs.fetchurl (hash below) and embedded as JSON at render time
# (no reconcile-time fetch), rewritten from the Prometheus datasource type to
# the VictoriaMetrics metrics plugin's. As a GrafanaDashboard CR it maps its
# `DS_PROMETHEUS` input to the `VictoriaMetrics` datasource created by
# ./grafana.nix. The CRD comes from grafana-operator, so the dashboard applies
# once that app exists.
#
# Rules: a VMRule in monitoring, evaluated by VMAlert (./alerting.nix).
# Note the exporter reports a failure to reach upsd as a Prometheus
# invalid metric (`network_ups_tools_error` is never a valid sample): the
# scrape fails and vmagent records `up == 0`, which is what the unreachable
# alert uses. Battery replacement is NUT's `ups.status` `RB` flag
# (`network_ups_tools_ups_status{flag="RB"}`).
#
# Optional Pi node metrics are deliberately not here: the operator answered
# INFRA-2's question 3 ("Journals and the Pis, your defaults sound good"),
# and the default was to skip node_exporter on the NUT Pis and the 9100
# forward rule; only UPS data via upsd is collected.
{ config, ipam, ... }:
{
  den.aspects.nut-ups.k8s =
    {
      lib,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      namespace = "monitoring";
      name = "nut-exporter";
      port = 9199;
      jobName = "nut-exporter";
      vmDatasourceType = "victoriametrics-metrics-datasource";

      retry = {
        limit = 10;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };

      # The NUT nodes from IPAM, each with the UPS name its host serves
      # (modules/hosts.nix). Both systems' hosts are searched so this does not
      # assume which arch the Pis are declared under.
      denHosts = (config.den.hosts.x86_64-linux or { }) // (config.den.hosts.aarch64-linux or { });
      power = ipam.networks.shamrock-power;
      nutTargets = map (
        node:
        let
          host =
            denHosts.${node.hostname}
              or (throw "nut-ups: shamrock-power node '${node.hostname}' has no host in modules/hosts.nix");
          ups =
            if host ? ups.name then
              host.ups.name
            else
              throw "nut-ups: NUT host '${node.hostname}' has no ups.name in modules/hosts.nix";
        in
        {
          inherit (node) hostname ipAddress;
          inherit ups;
        }
      ) (power.members ++ power.peers);

      image = buildNixImage {
        name = "nut-exporter";
        config.entrypoint = [ "${pkgs.prometheus-nut-exporter}/bin/nut_exporter" ];
      };

      # battery.runtime is not in the exporter's default list, and the
      # dashboard and runtime alert need it; the rest cover its panels and
      # the low-charge/voltage context. Variables a UPS does not report are
      # simply absent.
      nutVars = [
        "battery.charge"
        "battery.charge.low"
        "battery.charge.warning"
        "battery.runtime"
        "battery.runtime.low"
        "battery.voltage"
        "battery.voltage.low"
        "battery.voltage.high"
        "battery.voltage.nominal"
        "input.voltage"
        "input.voltage.nominal"
        "output.voltage"
        "ups.load"
        "ups.status"
      ];

      labels."app.kubernetes.io/name" = name;

      # Pinned upstream dashboard, rewritten to the VictoriaMetrics metrics
      # datasource plugin (as ./grafana.nix does for kube-prometheus').
      dashboardSource = pkgs.fetchurl {
        url = "https://raw.githubusercontent.com/DRuggeri/nut_exporter/v3.2.5/dashboard/dashboard.json";
        hash = "sha256-nVnFea8boSL1vKS4oYshfNdA2YXqB9GC7pKobRhhGo4=";
      };
      dashboardJson =
        pkgs.runCommand "nut-ups-grafana-dashboard.json"
          {
            nativeBuildInputs = [ pkgs.jq ];
          }
          ''
            jq -c --arg vm ${vmDatasourceType} '
              walk(if type == "object" and .type? == "prometheus" then .type = $vm else . end)
              | .__inputs = ((.__inputs // []) | map(
                  if .type? == "datasource" then
                    .pluginId = $vm | .pluginName = "VictoriaMetrics" | .label = "VictoriaMetrics"
                  else . end
                ))
            ' ${dashboardSource} > $out
          '';

      # One alert per failure mode; every expression keeps the target's `ups`
      # and `host` labels for the annotations.
      mkAlert = alert: expr: forTime: severity: summary: description: {
        inherit alert expr;
        for = forTime;
        labels.severity = severity;
        annotations = { inherit summary description; };
      };

      vmStaticScrape = {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMStaticScrape";
        metadata = {
          name = "nut-ups";
          inherit namespace;
        };
        spec = {
          jobName = jobName;
          targetEndpoints = map (target: {
            targets = [ target.ipAddress ];
            labels = {
              ups = target.ups;
              host = target.hostname;
            };
            path = "/ups_metrics";
            interval = "30s";
            scrapeTimeout = "10s";
            relabelConfigs = [
              {
                # The static target is the NUT node's shamrock-power
                # address; the exporter takes it as `?server=`.
                sourceLabels = [ "__address__" ];
                targetLabel = "__param_server";
              }
              {
                sourceLabels = [ "ups" ];
                targetLabel = "__param_ups";
              }
              {
                sourceLabels = [ "host" ];
                targetLabel = "instance";
              }
              {
                targetLabel = "__address__";
                replacement = "${name}.${namespace}.svc:${toString port}";
              }
            ];
          }) nutTargets;
        };
      };

      vmRule = {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMRule";
        metadata = {
          name = "nut-ups";
          inherit namespace;
        };
        spec.groups = [
          {
            name = "nut-ups";
            interval = "30s";
            rules = [
              (mkAlert "UPSOnBattery" ''network_ups_tools_ups_status{job="${jobName}",flag="OB"} == 1'' "1m"
                "warning"
                "UPS {{ $labels.ups }} on {{ $labels.host }} is on battery"
                "Mains power is out; the UPS is running from its battery. Check first: the UPS dashboard (Grafana > UPS) for remaining runtime and load, and whether other UPSes are on battery too (mains power)."
              )
              (mkAlert "UPSLowBattery" ''network_ups_tools_ups_status{job="${jobName}",flag="LB"} == 1'' "30s"
                "critical"
                "UPS {{ $labels.ups }} on {{ $labels.host }} has a low battery"
                "The UPS reports its low-battery flag; shutdown is near. Check first: the UPS dashboard for charge and runtime, whether upsmon has begun shutting hosts down, and mains power."
              )
              (mkAlert "UPSLowRuntime" ''network_ups_tools_battery_runtime{job="${jobName}"} < 300'' "1m"
                "critical"
                "UPS {{ $labels.ups }} on {{ $labels.host }} has under 5 minutes of runtime"
                "The UPS's estimated battery runtime is below 300 seconds. Check first: the UPS dashboard for load and battery charge, and whether upsmon is already shutting hosts down; check mains power."
              )
              (mkAlert "UPSOverload" ''network_ups_tools_ups_status{job="${jobName}",flag="OVER"} == 1'' "1m"
                "critical"
                "UPS {{ $labels.ups }} on {{ $labels.host }} is overloaded"
                "The UPS reports an overload; shed load before it cuts output. Check first: the UPS dashboard for load and input voltage, then shed non-critical load."
              )
              (mkAlert "UPSBatteryNeedsReplacement"
                ''network_ups_tools_ups_status{job="${jobName}",flag="RB"} == 1''
                "5m"
                "warning"
                "UPS {{ $labels.ups }} on {{ $labels.host }} needs a battery replacement"
                "The UPS reports the replace-battery (RB) status flag. Check first: the UPS dashboard (battery voltage and charge) and the battery's age, then plan the replacement."
              )
              (mkAlert "UPSExporterUnreachable" ''up{job="${jobName}"} == 0'' "2m" "critical"
                "nut_exporter cannot scrape UPS {{ $labels.ups }} on {{ $labels.host }}"
                "The exporter's scrape of upsd failed. nut_exporter returns an invalid metric when it cannot connect, so the target is down (up == 0). Check first: the exporter pod (`kubectl -n monitoring get pods -l app.kubernetes.io/name=nut-exporter`), `ssh <host> systemctl status nut` on the NUT node, and greennet's firewall path."
              )
            ];
          }
        ];
      };

      grafanaDashboard = {
        apiVersion = "grafana.integreatly.org/v1beta1";
        kind = "GrafanaDashboard";
        metadata = {
          name = "nut-ups";
          inherit namespace;
          annotations."argocd.argoproj.io/sync-wave" = "1";
        };
        spec = {
          # The instance label ./grafana.nix puts on the Grafana CR.
          instanceSelector.matchLabels.dashboards = "grafana";
          folder = "UPS";
          json = builtins.readFile dashboardJson;
          datasources = [
            {
              inputName = "DS_PROMETHEUS";
              datasourceName = "VictoriaMetrics";
            }
          ];
        };
      };
    in
    {
      applications.nut-ups = {
        inherit namespace;
        syncPolicy = {
          inherit retry;
        };

        resources.deployments.nut-exporter.spec = {
          replicas = 1;
          selector.matchLabels = labels;
          template = {
            metadata.labels = labels;
            spec = {
              automountServiceAccountToken = false;
              securityContext = {
                runAsNonRoot = true;
                runAsUser = 65532;
                runAsGroup = 65532;
                seccompProfile.type = "RuntimeDefault";
              };
              containers = [
                {
                  name = name;
                  image = "nix:0${image}";
                  imagePullPolicy = "IfNotPresent";
                  args = [
                    "--web.listen-address=:${toString port}"
                    "--nut.vars_enable=${lib.concatStringsSep "," nutVars}"
                  ];
                  ports = [
                    {
                      name = "metrics";
                      containerPort = port;
                      protocol = "TCP";
                    }
                  ];
                  # Probe the exporter's own telemetry path, not
                  # /ups_metrics: a bare /ups_metrics has no ups/server
                  # query, so it tries 127.0.0.1:3493 and returns 500 with no
                  # UPS there, which would restart a healthy exporter.
                  livenessProbe = {
                    httpGet = {
                      path = "/metrics";
                      port = port;
                    };
                    initialDelaySeconds = 5;
                    periodSeconds = 30;
                  };
                  readinessProbe.httpGet = {
                    path = "/metrics";
                    port = port;
                  };
                  resources = {
                    requests = {
                      cpu = "10m";
                      memory = "32Mi";
                    };
                    limits.memory = "64Mi";
                  };
                  securityContext = {
                    allowPrivilegeEscalation = false;
                    capabilities.drop = [ "ALL" ];
                    readOnlyRootFilesystem = true;
                  };
                }
              ];
            };
          };
        };

        resources.services.nut-exporter.spec = {
          type = "ClusterIP";
          selector = labels;
          ports = [
            {
              name = "metrics";
              port = port;
              targetPort = "metrics";
              protocol = "TCP";
            }
          ];
        };

        yamls = map builtins.toJSON [
          vmStaticScrape
          vmRule
          grafanaDashboard
        ];
      };
    };
}
