# CloudNativePG: the cluster's PostgreSQL operator. A database is a CNPG
# `Cluster` object in its app's namespace: the operator runs the instances
# (one primary, streaming replicas, failover), their certificates, and the
# `<cluster>-app` Secret an app reads its connection string from.
#
# Deployed as a foundation for anything here that needs Postgres; the first
# tenant is attic's metadata (./nix-cache.nix), chosen over SQLite so atticd
# can run as replicas (2026-12-03). The operator itself is stateless; each
# database's data is on its own PVCs (ceph-block).
#
# The chart, from cloudnative-pg/charts, with its CRDs. Two operator
# replicas (leader election), spread over nodes: the admission webhooks
# fail closed, so with no operator, no Cluster can be changed.
#
# In the ambient mesh (./istio.nix), as is every namespace of its
# databases. The API server calls the webhooks from the host, outside the
# mesh, and ztunnel passes that through. The operator reaches each
# instance's manager (:8000) over HBONE, so a database's AuthorizationPolicy
# can name the operator's service account.
#
# Monitoring: the chart's own PodMonitor is enabled
# (`monitoring.podMonitorEnabled`), selecting the operator pods in
# `cnpg-system` on port `metrics` 8080, path /metrics. The app retries so a
# first sync before the day-2 prometheus-operator CRDs (from
# ./victoria-metrics.nix) are served lands on a later attempt. Each database
# Cluster gets its own PodMonitor from ./_monitoring.nix next to its
# AuthorizationPolicy, which admits VMAgent on 9187.
#
# Dashboard (GrafanaDashboard `cnpg` in `monitoring`, for ./grafana.nix):
# CloudNativePG's own `cloudnative-pg/grafana-dashboards` chart JSON
# (cluster-v0.0.6), pinned with fetchurl. It is built through
# ./_grafana-dashboard.nix: its `DS_PROMETHEUS` input maps to VictoriaMetrics,
# the stale `{"uid": "prometheus"}` row-panel references become the same input,
# and its one server-side expression uses Grafana's `__expr__` datasource.
#
# Alerts (VMRule `cnpg` in `monitoring`, for ./alerting.nix):
#   - the operator release's own sample rules
#     (docs/src/samples/monitoring/prometheusrule.yaml at v1.30.2, pinned):
#     long transactions, waiting backends, XID age, replication lag over
#     5 minutes, WAL archiving failing, deadlocks, and a replica whose WAL
#     receiver is down (ReplicaFailingReplication);
#   - CNPGInstanceDown: an instance's exporter reports PostgreSQL down;
#   - CNPGFailover, a LogsQL rule (VictoriaLogs): the operator logs
#     "Failing over" with the new primary when it promotes a replica after
#     the primary failed. A log line is the event itself; from metrics it
#     would be a guess at which pod stopped being in recovery, which a
#     planned switchover (a rolling update) does too. vlagent parses the
#     operator's JSON lines, so `namespace`, `name` and `newPrimary` are
#     fields.
#
# Version: chart 0.29.2, operator 1.30.2 (2026-11-17).
{
  den.aspects.cnpg.k8s =
    {
      cluster,
      lib,
      pkgs,
      ...
    }:
    let
      chartVersion = "0.29.2";
      operatorVersion = "1.30.2";
      rules = import ./_alert-rules.nix { inherit lib pkgs; };
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };
      checkFirst = "`kubectl -n {{ $labels.namespace }} get clusters.postgresql.cnpg.io` and `describe` the Cluster (its status names the primary and each instance's state), then the instance pod's logs and the operator's (Grafana > Explore > VictoriaLogs, {kubernetes.pod_namespace=\"cnpg-system\"}).";
      vmRule = rules.vmRule "cnpg" (
        rules.pinnedGroups {
          name = "cnpg";
          src = pkgs.fetchurl {
            url = "https://raw.githubusercontent.com/cloudnative-pg/cloudnative-pg/v${operatorVersion}/docs/src/samples/monitoring/prometheusrule.yaml";
            hash = "sha256-iKe3IVLus3VzgowkimaeHwe1iqkqxK5ntdvlKTi2ljA=";
          };
          path = ".spec.groups";
          inherit checkFirst;
        }
        ++ [
          {
            name = "cnpg-instances";
            rules = [
              (rules.alert {
                name = "CNPGInstanceDown";
                expr = "cnpg_collector_up == 0";
                for = "5m";
                severity = "critical";
                summary = "PostgreSQL in {{ $labels.namespace }}/{{ $labels.pod }} is down";
                description = "The instance manager's exporter cannot reach its PostgreSQL. If it is the primary, CNPG fails over; if a replica, the Cluster runs degraded. Check first: ${checkFirst}";
              })
            ];
          }
          {
            name = "cnpg-failover";
            type = "vlogs";
            interval = "1m";
            rules = [
              (rules.alert {
                name = "CNPGFailover";
                expr = ''_time:5m {kubernetes.pod_namespace="${namespace}"} "Failing over" | stats by (namespace, name, newPrimary) count() as failovers'';
                severity = "warning";
                summary = "CNPG failed {{ $labels.namespace }}/{{ $labels.name }} over to {{ $labels.newPrimary }}";
                description = "The operator promoted {{ $labels.newPrimary }} because the primary was unhealthy (not a planned switchover). The database is back, but find out why the old primary failed. Check first: ${checkFirst}";
              })
            ];
          }
        ]
      );
      dashboard = mkDashboard {
        name = "cnpg";
        folder = "Apps";
        url = "https://raw.githubusercontent.com/cloudnative-pg/grafana-dashboards/cluster-v0.0.6/charts/cluster/grafana-dashboard.json";
        hash = "sha256-FJOkB3GQaTRHOG/p9Lp4aGv+eT+1nbGlYmaNmbZniMM=";
        inputNames = [ "DS_PROMETHEUS" ];
      };
      namespace = "cnpg-system";
      multiNode = builtins.length cluster.nodes > 1;
      retry = {
        limit = 10;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };
    in
    {
      applications.cnpg = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";
        syncPolicy = {
          # The CRDs are too big for client-side apply's last-applied
          # annotation.
          syncOptions.serverSideApply = true;
          # The chart's PodMonitor needs the prometheus-operator CRDs from
          # ./victoria-metrics.nix, which a first sync on a fresh cluster may
          # not have yet.
          inherit retry;
        };

        helm.releases.cloudnative-pg = {
          chart = pkgs.fetchurl {
            url = "https://github.com/cloudnative-pg/charts/releases/download/cloudnative-pg-v${chartVersion}/cloudnative-pg-${chartVersion}.tgz";
            hash = "sha256-nfPwdOyqivECd60VWJlHBhjqmlZdfHxIGHvceIdlWWA=";
          };
          values = {
            fullnameOverride = "cnpg";
            replicaCount = if multiNode then 2 else 1;
            # Scrape the operator itself: the chart creates a PodMonitor
            # selecting app.kubernetes.io/name: cloudnative-pg on port
            # `metrics` (8080), path /metrics, in cnpg-system.
            monitoring.podMonitorEnabled = true;
            topologySpreadConstraints = [
              {
                maxSkew = 1;
                topologyKey = "kubernetes.io/hostname";
                whenUnsatisfiable = "ScheduleAnyway";
                labelSelector.matchLabels."app.kubernetes.io/name" = "cloudnative-pg";
              }
            ];
          };
        };

        yamls = [
          (builtins.toJSON vmRule)
          (builtins.toJSON dashboard)
        ];
      };
    };
}
