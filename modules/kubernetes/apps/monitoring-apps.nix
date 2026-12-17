# Day-2 scrape objects for targets whose own apps cannot carry them:
# CoreDNS and Istio (bootstrap) and metrics-server and cloudflared (day-2,
# without a scrape object of their own). One Argo app, `monitoring-apps`, in
# namespace `monitoring`. VMAgent's `selectAllByDefault: true`
# (./victoria-metrics.nix) picks these objects up from there.
#
# The namespace and the VictoriaMetrics operator CRDs belong to
# ./victoria-metrics.nix, so this app creates neither; it retries until both
# exist (a fresh-cluster first sync can land before `victoria-metrics-operator`
# has established the CRDs).
#
# Targets (checked against the live hellebore cluster and the pinned charts,
# 2026-12-17):
#
#   CoreDNS          VMServiceScrape  kube-system  Service kube-dns
#                    (k8s-app=kube-dns), port metrics 9153, /metrics.
#                    The Service carries prometheus.io/scrape=true, not its
#                    pods, so the cluster-wide `prometheus-annotations`
#                    VMPodScrape in ./victoria-metrics.nix does not catch it.
#   istiod           VMPodScrape      istio-system, app.kubernetes.io/name=istiod,
#                    port http-monitoring 15014, /metrics.
#   ztunnel          VMPodScrape      istio-system, app.kubernetes.io/name=ztunnel,
#                    port ztunnel-stats 15020, /metrics.
#   metrics-server   VMServiceScrape  kube-system, Service metrics-server,
#                    port https (443 -> 10250), scheme https, /metrics.
#   cloudflared      VMPodScrape      cloudflared, app=cloudflared,
#                    port metrics 2000, /metrics.
#
# CoreDNS and Istio are bootstrap (`coredns.nix` and `istio.nix` are applied
# by every node before the prometheus-operator / VM CRDs exist), so their
# scrape objects live here instead; neither bootstrap config is touched.
#
# metrics-server TLS: the chart issues a self-signed CA/certificate through
# cert-manager into the `kube-system/metrics-server` Secret (`ca.crt`), but
# the VM operator v0.76.0 resolves a scrape endpoint's `tlsConfig` Secret and
# ConfigMap references in the VMServiceScrape's own namespace, not the
# target's: `generateServiceScrapeConfig` passes `sc.Namespace` to
# `addEndpointAuthTo`, and `AssetsCache.BuildTLSCreds` loads the Secret from
# that namespace. A `tlsConfig.ca.secret` here would therefore look for
# `monitoring/metrics-server` and fail to build the scrape config.
# `tlsConfig.caFile` is also out: VMAgent only mounts its ServiceAccount CA,
# and this certificate is signed by metrics-server's own self-signed issuer,
# not the cluster CA. So verification is skipped with
# `insecureSkipVerify: true`, the safe internal-only fallback: the target is
# a ClusterIP Service reachable only inside kube-system (unmeshed, no
# NetworkPolicy or AuthorizationPolicy, not published beyond the cluster),
# the scrape is a plain GET /metrics with no credentials, and the API
# server's APIService still verifies metrics-server against that CA
# (./metrics-server.nix). Revisit if the operator learns cross-namespace
# secret refs or the CA is copied into `monitoring`.
#
# cloudflared already runs `--metrics 0.0.0.0:2000` (./cloudflared.nix). An
# explicit VMPodScrape is used instead of adding prometheus.io/scrape and
# prometheus.io/port annotations to the pod template: annotations would roll
# the connectors (public ingress) and only work through the cluster-wide
# annotation scrape, while this leaves the Deployment untouched and keeps the
# scrape with the others here.
#
# No new NetworkPolicy or AuthorizationPolicy is needed: kube-system and
# istio-system are unmeshed with no policies, and cloudflared is ambient but
# has no policies either (no new policies anywhere in this app).
{ ... }:
{
  den.aspects.monitoring-apps.k8s =
    { ... }:
    let
      namespace = "monitoring";

      retry = {
        limit = 10;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };

      objects = [
        # CoreDNS: Service kube-dns in kube-system, metrics 9153.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "coredns";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "kube-system" ];
            selector.matchLabels."k8s-app" = "kube-dns";
            endpoints = [
              {
                port = "metrics";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        # istiod: http-monitoring 15014.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "istiod";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "istio-system" ];
            selector.matchLabels."app.kubernetes.io/name" = "istiod";
            jobLabel = "app.kubernetes.io/name";
            podMetricsEndpoints = [
              {
                port = "http-monitoring";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        # ztunnel: ztunnel-stats 15020 (one DaemonSet pod per node).
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "ztunnel";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "istio-system" ];
            selector.matchLabels."app.kubernetes.io/name" = "ztunnel";
            jobLabel = "app.kubernetes.io/name";
            podMetricsEndpoints = [
              {
                port = "ztunnel-stats";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        # metrics-server: HTTPS on the Service's `https` port; TLS fallback is
        # explained in the header.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "metrics-server";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "kube-system" ];
            selector.matchLabels = {
              "app.kubernetes.io/name" = "metrics-server";
              "app.kubernetes.io/instance" = "metrics-server";
            };
            endpoints = [
              {
                port = "https";
                scheme = "https";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
                tlsConfig.insecureSkipVerify = true;
              }
            ];
          };
        }

        # cloudflared: existing --metrics 0.0.0.0:2000, no Deployment change.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "cloudflared";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "cloudflared" ];
            selector.matchLabels.app = "cloudflared";
            jobLabel = "app";
            podMetricsEndpoints = [
              {
                port = "metrics";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }
      ];
    in
    {
      applications.monitoring-apps = {
        inherit namespace;
        syncPolicy = {
          inherit retry;
        };
        yamls = map builtins.toJSON objects;
      };
    };
}
