# metrics-server: the resource metrics API (metrics.k8s.io), for
# HorizontalPodAutoscalers (istiod's, ./istio.nix) and `kubectl top`.
#
# Day-2, synced by Argo CD: nothing on the floor needs it. An aggregated API
# that is down only makes `metrics.k8s.io` unavailable (HPAs hold their
# replica count, `kubectl top` fails); it doesn't block the rest of the API.
#
# TLS is verified both ways, without --kubelet-insecure-tls or an
# insecureSkipTLSVerify APIService:
#
#   - metrics-server -> kubelets: every kubelet serves a certificate from
#     the cluster CA with the node's addresses as SANs (../node/pki.nix),
#     and metrics-server verifies against its service-account CA, which is
#     that same CA (the controller-manager's --root-ca-file). It dials each
#     node's InternalIP, the node-network address in those SANs; node names
#     don't resolve in cluster DNS. The kubelets authenticate its token and
#     authorize nodes/metrics through the API server (webhook mode,
#     ../node/kubelet.nix).
#   - API server -> metrics-server: the chart's cert-manager mode. A
#     self-signed Issuer and a Certificate for the Service name, and
#     cert-manager's cainjector writes that certificate into the APIService's
#     caBundle. The rendered APIService carries no caBundle, so Argo never
#     fights cainjector for it. (The chart's `helm` mode would generate the
#     certificate at template time: a new one, and a new store path, on
#     every render.)
#
# In kube-system, which istio-cni leaves out of the mesh: the API server
# reaches aggregated APIs directly, and metrics-server reaches kubelets on
# host addresses, neither of which the mesh would add anything to.
#
# Version: chart 3.14.0 (newest, 2026-08-19), image v0.9.1 (newest,
# 2026-10-29; the chart ships v0.9.0).
{
  den.aspects.metrics-server.k8s =
    { cluster, pkgs, ... }:
    let
      chartVersion = "3.14.0";
      multiNode = builtins.length cluster.nodes > 1;
      selectorLabels = {
        "app.kubernetes.io/name" = "metrics-server";
        "app.kubernetes.io/instance" = "metrics-server";
      };
    in
    {
      applications.metrics-server = {
        namespace = "kube-system";
        # The Issuer and Certificate are cert-manager kinds; until those CRDs
        # are served (a fresh cluster), the retry lands them.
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

        helm.releases.metrics-server = {
          chart = pkgs.fetchurl {
            url = "https://github.com/kubernetes-sigs/metrics-server/releases/download/metrics-server-helm-chart-${chartVersion}/metrics-server-${chartVersion}.tgz";
            hash = "sha256-wsoRhcAebn9T3Rt9Ex8Mmz+lDgA+0Gi3hFY6G1o0IqE=";
          };
          values = {
            image.tag = "v0.9.1";

            tls.type = "cert-manager";
            apiService.insecureSkipTLSVerify = false;

            # The chart's defaults, but InternalIP only: it is the address
            # in the kubelet certificates' SANs, and the chart's fallbacks
            # (ExternalIP, Hostname) would fail verification or DNS.
            defaultArgs = [
              "--cert-dir=/tmp"
              "--kubelet-preferred-address-types=InternalIP"
              "--kubelet-use-node-status-port"
              "--metric-resolution=15s"
            ];

            # One per node where there are several, so a node down leaves
            # the API up.
            replicas = if multiNode then 2 else 1;
            podDisruptionBudget = {
              enabled = multiNode;
              minAvailable = 1;
            };
            topologySpreadConstraints = [
              {
                maxSkew = 1;
                topologyKey = "kubernetes.io/hostname";
                whenUnsatisfiable = "DoNotSchedule";
                labelSelector.matchLabels = selectorLabels;
              }
            ];
          };
        };
      };
    };
}
