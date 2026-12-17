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
# Version: chart 0.29.2, operator 1.30.2 (2026-11-17).
{
  den.aspects.cnpg.k8s =
    { cluster, pkgs, ... }:
    let
      chartVersion = "0.29.2";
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
      };
    };
}
