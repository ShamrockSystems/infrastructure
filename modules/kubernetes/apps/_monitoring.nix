# Shared facts and policy fragments for scraping app metrics with the
# cluster's VMAgent (./victoria-metrics.nix), and the builder for a
# CloudNativePG database's PodMonitor. One home for the VMAgent identity and
# the mesh/network policy rules every scrape target needs. It also holds the
# host ingest VMAuth's pod port and labels, shared by its own ingress policy
# (./victoria-metrics.nix) and the KubeVirt VM egress rules that reach it
# (./kubevirt-vms.nix).
#
# Why a helper rather than per-app strings: every database's Istio ALLOW
# AuthorizationPolicy, every NetworkPolicy admitting metrics scrapes, and any
# CiliumNetworkPolicy naming the scraper must agree on the VMAgent's pod
# identity and ServiceAccount. The VM operator names the VMAgent
# `vmagent-<cluster.name>`, running in namespace `monitoring` in the ambient
# mesh (verified live 2026-12-17: ServiceAccount `vmagent-hellebore`, pod
# labels `app.kubernetes.io/name=vmagent`,
# `app.kubernetes.io/instance=hellebore`). Derive it from the cluster entity
# so a second cluster never hard-codes hellebore.
#
# Usage (import like ./_workload-identity.nix):
#   let monitoring = import ./_monitoring.nix; in
#   ...
#   # Istio ALLOW AuthorizationPolicy rule, appended to spec.rules:
#   (monitoring.allowVmagent cluster [ 9187 ])
#   # Kubernetes NetworkPolicy ingress rule:
#   (monitoring.allowMonitoringIngress [ 9000 ])
#   # CiliumNetworkPolicy fromEndpoints:
#   monitoring.vmagentCiliumPeers cluster
#   # CNPG database Cluster PodMonitor, in the database's namespace:
#   (monitoring.cnpgPodMonitor { name = "attic-db"; inherit namespace; })
#
# The VM operator converts a PodMonitor to a VMPodScrape. The CNPG builder
# selects the database's instance pods by `cnpg.io/cluster: <name>`, on their
# `metrics` container port (9187), path /metrics, with VMAgent's 30s interval
# and 15s scrape timeout. Do not use CNPG's deprecated
# `spec.monitoring.enablePodMonitor`: operator 1.30.2 marks it for removal
# and tells users to create a PodMonitor manually.
let
  namespace = "monitoring";
  toList = x: if builtins.isList x then x else [ x ];
  vmagentName = cluster: "vmagent-${cluster.name}";
in
rec {
  inherit namespace;

  # Host telemetry ingest VMAuth (./victoria-metrics.nix): the container port
  # Cilium policy sees after the load balancer's port 80 is translated to
  # the pod, and the pod labels that select only it (not vmalert's VMAuth on
  # the same port in the same namespace).
  ingestName = "ingest";
  ingestPort = 8427;
  ingestLabels = {
    "app.kubernetes.io/name" = "vmauth";
    "app.kubernetes.io/instance" = ingestName;
  };

  vmagentServiceAccount = cluster: vmagentName cluster;

  # Istio ambient identity of the VMAgent pod, for AuthorizationPolicy
  # `source.principals`.
  vmagentPrincipal = cluster: "cluster.local/ns/${namespace}/sa/${vmagentName cluster}";

  # Pod labels Cilium sees in an ambient namespace, for CiliumNetworkPolicy
  # `fromEndpoints`.
  vmagentLabels = cluster: {
    "k8s:io.kubernetes.pod.namespace" = namespace;
    "app.kubernetes.io/name" = "vmagent";
    "app.kubernetes.io/instance" = cluster.name;
  };

  # One rule for an Istio AuthorizationPolicy (action ALLOW).
  allowVmagent = cluster: ports: {
    from = [ { source.principals = [ (vmagentPrincipal cluster) ]; } ];
    to = [ { operation.ports = map toString (toList ports); } ];
  };

  # One ingress rule for a Kubernetes NetworkPolicy: from the monitoring
  # namespace on the given TCP ports (namespaceSelector matches the automatic
  # kubernetes.io/metadata.name label).
  allowMonitoringIngress = ports: {
    from = [
      { namespaceSelector.matchLabels."kubernetes.io/metadata.name" = namespace; }
    ];
    ports = map (p: {
      protocol = "TCP";
      port = p;
    }) (toList ports);
  };

  # CiliumNetworkPolicy peer selector for VMAgent pods (e.g. OpenBao's
  # metrics-only listener).
  vmagentCiliumPeers = cluster: [ { matchLabels = vmagentLabels cluster; } ];

  # Builder for one CNPG Cluster's instance PodMonitor; the VM operator
  # converts it to a VMPodScrape. It belongs in the database's namespace,
  # next to the Cluster and its AuthorizationPolicy.
  cnpgPodMonitor =
    {
      name,
      namespace,
      interval ? "30s",
      scrapeTimeout ? "15s",
    }:
    {
      apiVersion = "monitoring.coreos.com/v1";
      kind = "PodMonitor";
      metadata = { inherit name namespace; };
      spec = {
        selector.matchLabels."cnpg.io/cluster" = name;
        podMetricsEndpoints = [
          {
            port = "metrics";
            path = "/metrics";
            inherit interval scrapeTimeout;
          }
        ];
      };
    };
}
