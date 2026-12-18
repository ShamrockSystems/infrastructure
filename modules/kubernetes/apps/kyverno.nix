# Kyverno: cluster-wide policy engine (`policies.kyverno.io/v1` CEL policies).
#
# Deployed initially to sync `edp-keycloak-operator`'s generated confidential
# client secrets (for example `keycloak/keycloak-client-web-projects-secret`)
# into app namespaces via `GeneratingPolicy`, avoiding manual secret copying
# into sops, and as a foundation for cluster-wide policies.
#
# Safety on hellebore:
#   - Admission webhooks exclude bootstrap and core platform namespaces
#     (`kube-system`, `istio-system`, `argocd`, `rook-ceph`, `cnpg-system`,
#     `kubevirt`, `cdi`, and `kyverno` via `excludeKyvernoNamespace = true`)
#     and `excludeBootstrapResources` skips Nodes and CSRs, so Kyverno cannot
#     deadlock node boots, CNI/mesh startup, or storage recovery.
#   - `admissionController` and `backgroundController` run two replicas when
#     the cluster has multiple nodes.
#   - Helm hook Jobs (`legacyPolicyCheck`, `webhooksCleanup`) are off so Argo CD
#     does not manage one-shot hook Jobs.
#   - Kyverno 1.20 (`chart 3.10.0`) drops execution of legacy `kyverno.io/v1`
#     `ClusterPolicy`/`Policy`; write policies against `policies.kyverno.io/v1`.
#
# Monitoring: each controller's chart ServiceMonitor is enabled (admission,
# background, cleanup and reports); the chart creates four ServiceMonitors in
# `kyverno`, each selecting that controller's Service on port `metrics-port`
# (8000), path /metrics, 30s/25s over HTTP. The namespace is ambient with no
# NetworkPolicy (each controller's `networkPolicy.enabled` defaults false)
# and no AuthorizationPolicy, so VMAgent needs no extra policy. The existing
# sync retry also covers the ServiceMonitors needing the day-2
# prometheus-operator CRDs (./victoria-metrics.nix) on a fresh cluster.
# The chart's Grafana dashboard (`charts/kyverno/charts/grafana/dashboard/
# kyverno-dashboard.json` at v1.20.0) is pinned as the GrafanaDashboard
# `kyverno` in the Apps folder through ./_grafana-dashboard.nix; its
# DS_PROMETHEUS_KYVERNO placeholder maps to VictoriaMetrics. No upstream rules
# object: the chart's `prometheusRule.spec` defaults empty (the docs/CI examples
# are user-tuned starting points), so none are duplicated here.
#
# Version: chart 3.10.0, Kyverno v1.20.0 (2026-12-16).
{
  den.aspects.kyverno.k8s =
    { cluster, pkgs, ... }:
    let
      chartVersion = "3.10.0";
      namespace = "kyverno";
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };
      dashboard = mkDashboard {
        name = "kyverno";
        folder = "Apps";
        url = "https://raw.githubusercontent.com/kyverno/kyverno/v1.20.0/charts/kyverno/charts/grafana/dashboard/kyverno-dashboard.json";
        hash = "sha256-PORtq80y2/1m8QkdxNMImNDmW/87WYQ1WBYfQdhlQtY=";
        inputNames = [ "DS_PROMETHEUS_KYVERNO" ];
      };
      multiNode = builtins.length cluster.nodes > 1;
      excludedNamespaces = [
        "kube-system"
        "istio-system"
        "argocd"
        "rook-ceph"
        "cnpg-system"
        "kubevirt"
        "cdi"
      ];
    in
    {
      applications.kyverno = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";
        # Kyverno CRDs exceed client-side apply's last-applied annotation limit.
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

        helm.releases.kyverno = {
          chart = pkgs.fetchurl {
            url = "https://kyverno.github.io/kyverno/kyverno-${chartVersion}.tgz";
            hash = "sha256-VZYTktwIIes2cyPw6VhcBh3UQH73rakhvVbqFkLCowE=";
          };
          # Drop Helm test pods and upgrade-hook Jobs (Argo CD manages syncs).
          extraOpts = [ "--no-hooks" ];
          values = {
            crds.migration.enabled = false;
            upgrade.legacyPolicyCheck.enabled = false;
            webhooksCleanup.enabled = false;

            features.excludeBootstrapResources.enabled = true;

            config = {
              webhooks.namespaceSelector.matchExpressions = [
                {
                  key = "kubernetes.io/metadata.name";
                  operator = "NotIn";
                  values = excludedNamespaces;
                }
              ];
              resourceFilters = [
                "[Event,*,*]"
              ]
              ++ map (ns: "[*/*,${ns},*]") (
                excludedNamespaces
                ++ [
                  "kube-public"
                  "kube-node-lease"
                ]
              )
              ++ [ "[Node,*,*]" ];
            };

            admissionController = {
              replicas = if multiNode then 2 else 1;
              # Chart ServiceMonitors for all four controllers (see the header).
              serviceMonitor.enabled = true;
            };
            backgroundController = {
              replicas = if multiNode then 2 else 1;
              serviceMonitor.enabled = true;
              # GeneratingPolicy triggers on Secrets require cluster-scoped
              # read-only Secret list/watch for RBACPermissionsGranted and
              # generateExisting; write verbs stay scoped by namespace Roles.
              rbac.coreClusterRole.extraResources = [
                {
                  apiGroups = [ "" ];
                  resources = [ "secrets" ];
                  verbs = [
                    "get"
                    "list"
                    "watch"
                  ];
                }
              ];
            };
            cleanupController = {
              replicas = 1;
              serviceMonitor.enabled = true;
            };
            reportsController = {
              replicas = 1;
              serviceMonitor.enabled = true;
              # Policy status checks verify reporting RBAC for trigger kinds
              # ("Policy is not ready for reporting"); GeneratingPolicy on
              # Secrets needs read-only Secret get/list/watch here as well.
              rbac.clusterRole.extraResources = [
                {
                  apiGroups = [ "" ];
                  resources = [ "secrets" ];
                }
              ];
            };
          };
        };

        yamls = [ (builtins.toJSON dashboard) ];
      };
    };
}
