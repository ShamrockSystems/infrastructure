# Day-2 scrape objects for targets whose own apps cannot carry them:
# Cilium, CoreDNS, Istio and Argo CD (bootstrap), metrics-server and cloudflared
# (day-2, without a scrape object of their own), and OpenBao's dedicated
# metrics-only listener (day-2; the scrape lives here with the others), plus
# the pinned GrafanaDashboard CRs for the two bootstrap apps (CoreDNS from
# dotdc/grafana-dashboards-kubernetes v3.3.0, since CoreDNS ships no dashboard;
# Argo CD from argoproj/argo-cd v3.6.3 examples/dashboard.json). One Argo app,
# `monitoring-apps`, in
# namespace `monitoring`. VMAgent's `selectAllByDefault: true`
# (./victoria-metrics.nix) picks these objects up from there.
# Rook/Ceph's mgr and exporter are deliberately not here: Rook v1.21.3
# creates those ServiceMonitors itself when `CephCluster.spec.monitoring.enabled`
# is true (see ./rook-ceph.nix), and the VM operator converts them to
# VMServiceScrapes, so day-2 duplicates would double-scrape both endpoints.
#
# The namespace and the VictoriaMetrics operator CRDs belong to
# ./victoria-metrics.nix, so this app creates neither; it retries until both
# exist (a fresh-cluster first sync can land before `victoria-metrics-operator`
# has established the CRDs).
#
# Targets (checked against the live hellebore cluster and the pinned charts,
# 2026-12-17):
#
#   cilium-agent     VMPodScrape      kube-system, k8s-app=cilium, port
#                    prometheus 9962, /metrics. One DaemonSet pod per node
#                    (hostNetwork, so target = node IP:9962). Enabled in
#                    ./cilium.nix; the chart's own prometheus.io annotations
#                    are dropped from `prometheus-annotations` to avoid
#                    double-scraping.
#   cilium-operator  VMPodScrape      kube-system, app.kubernetes.io/name=
#                    cilium-operator, port prometheus 9963, /metrics. Two
#                    hostNetwork replicas on separate nodes. Chart default
#                    operator.prometheus.enabled is already true; set
#                    explicitly in ./cilium.nix.
#                    Both scrapes cross node interfaces: Cilium agent/operator
#                    listen on hostNetwork/node IP, and VMAgent (one replica
#                    on hellebore2) reaches the other nodes over cluster40.
#                    The node firewall in ../node/kubernetes.nix therefore
#                    allows TCP 9962/9963 on the node interface; same-node
#                    traffic already passes via the `iifname "lxc*" accept`
#                    rule. kube-system is unmeshed and has no policies.
#                    Do not add Hubble metrics here; the Hubble flow-metrics
#                    metric set is a separate decision.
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
#   argocd           VMServiceScrape  argocd, one per chart metrics Service:
#                    argocd-application-controller-metrics 8082,
#                    argocd-server-metrics 8083,
#                    argocd-repo-server-metrics 8084,
#                    argocd-applicationset-controller-metrics 8080,
#                    all port http-metrics, /metrics. The chart's own
#                    ServiceMonitors stay off in ./argocd.nix.
#   openbao          VMPodScrape      openbao, app.kubernetes.io/name=openbao,
#                    port metrics 8203, https, /v1/sys/metrics with
#                    format=prometheus, serverName bao.lan.shamrock.systems.
#                    All three servers (including standbys) are scraped
#                    directly; 8203 is not on the LoadBalancer Service and
#                    the CiliumNetworkPolicy in ./openbao.nix admits only
#                    VMAgent. The metrics-only listener is unauthenticated
#                    and disallows metrics on the primary 8200 listener.
#   projects         VMPodScrape      projects, app=projects, port api 8081,
#                    /metrics. Cluster-internal API listener only (never the
#                    public 8080 UI listener); namespace `projects` is ambient
#                    with no AuthorizationPolicy on the app pod (only on
#                    projects-db). Serves Go/process, pgxpool, active run/wait
#                    counts, HTTP, run-outcome, webhook and scheduler metrics
#                    (./_projects/internal/metrics). `grants` is intentionally
#                    not instrumented (low-volume, in-memory, minimal TCB);
#                    `transit-tracker` is an external Node/NestJS flake input.
#
# CoreDNS, Istio and Argo CD are bootstrap (`coredns.nix`, `istio.nix` and
# `argocd.nix` are applied by every node before the prometheus-operator / VM
# CRDs exist), so their scrape objects live here instead; the CoreDNS and
# Istio bootstrap configs stay untouched, and Argo's only change there is the
# metrics Services + NetworkPolicies in `argocd.nix` (its chart's
# ServiceMonitors are gated on `.Capabilities.APIVersions.Has` anyway).
# Argo's `argocd` namespace is in the ambient mesh with the chart's
# NetworkPolicies, `allow-hbone` and an explicit helper-generated
# `allow-monitoring` on the metrics ports (`argocd.nix`); `argocd-server`'s
# chart policy allows all ingress and cannot be narrowed additively.
#
# openbao TLS: the listener serves the Let's Encrypt certificate from
# cert-manager (`letsencrypt` issuer, DNS-01). VMAgent's image
# (`victoriametrics/vmagent:v1.157.0`, the Alpine-based tag, not
# `-scratch`) copies Alpine's ca-certificates into
# `/etc/ssl/certs/ca-certificates.crt`, which includes Let's Encrypt's roots,
# so the scrape verifies the certificate against the system roots with
# `tlsConfig.serverName: bao.lan.shamrock.systems`; no extra CA ConfigMap or
# mount is needed.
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
# the scrape is a plain GET /metrics, and the API
# server's APIService still verifies metrics-server against that CA
# (./metrics-server.nix). Revisit if the operator learns cross-namespace
# secret refs or the CA is copied into `monitoring`.
#
# metrics-server authorizes /metrics through the API server (delegated
# authorization), so an anonymous scrape gets 403. VMAgent sends its
# ServiceAccount token, whose ClusterRole already grants the /metrics
# nonResourceURL (./victoria-metrics.nix). Until 2026-12-20 the scrape had
# no token and was always down.
#
# cloudflared already runs `--metrics 0.0.0.0:2000` (./cloudflared.nix). An
# explicit VMPodScrape is used instead of adding prometheus.io/scrape and
# prometheus.io/port annotations to the pod template: annotations would roll
# the connectors (public ingress) and only work through the cluster-wide
# annotation scrape, while this leaves the Deployment untouched and keeps the
# scrape with the others here.
#
# No new NetworkPolicy or AuthorizationPolicy is needed for these four:
# kube-system and istio-system are unmeshed with no policies, and cloudflared
# is ambient but has no policies either (no new policies in this app; Argo
# CD's allow-monitoring lives with its app in `argocd.nix`). OpenBao's
# CiliumNetworkPolicy is in `openbao.nix`, next to its listener and pods.
{ ... }:
{
  den.aspects.monitoring-apps.k8s =
    { pkgs, ... }:
    let
      namespace = "monitoring";
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };

      retry = {
        limit = 10;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };

      objects = [
        # Cilium agent: DaemonSet pods (hostNetwork) in kube-system, port
        # prometheus 9962. Firewall/reachability notes in the header.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "cilium-agent";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "kube-system" ];
            selector.matchLabels."k8s-app" = "cilium";
            jobLabel = "app.kubernetes.io/name";
            podMetricsEndpoints = [
              {
                port = "prometheus";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        # Cilium operator: two hostNetwork replicas in kube-system, port
        # prometheus 9963. Firewall/reachability notes in the header.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "cilium-operator";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "kube-system" ];
            selector.matchLabels."app.kubernetes.io/name" = "cilium-operator";
            jobLabel = "app.kubernetes.io/name";
            podMetricsEndpoints = [
              {
                port = "prometheus";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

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
                bearerTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token";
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

        # projects: cluster-internal API port 8081 /metrics (never public 8080).
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "projects";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "projects" ];
            selector.matchLabels.app = "projects";
            jobLabel = "app";
            podMetricsEndpoints = [
              {
                port = "api";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        # OpenBao: all three servers' dedicated metrics-only listener on
        # 8203 (`metrics`), HTTPS with the Let's Encrypt certificate; TLS
        # roots are explained in the header.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "openbao";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "openbao" ];
            selector.matchLabels."app.kubernetes.io/name" = "openbao";
            jobLabel = "app.kubernetes.io/name";
            podMetricsEndpoints = [
              {
                port = "metrics";
                scheme = "https";
                path = "/v1/sys/metrics";
                params.format = [ "prometheus" ];
                interval = "30s";
                scrapeTimeout = "10s";
                tlsConfig.serverName = "bao.lan.shamrock.systems";
              }
            ];
          };
        }

        # Argo CD's four chart metrics Services (./argocd.nix enables the
        # component listeners). Each Service carries different labels (the
        # controller and application-set metrics Services share
        # `app.kubernetes.io/name: argocd-metrics`, told apart by component),
        # so select the exact metrics Service per component. One object per
        # component keeps `up` per component explicit.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "argocd-application-controller-metrics";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "argocd" ];
            selector.matchLabels = {
              "app.kubernetes.io/instance" = "argocd";
              "app.kubernetes.io/name" = "argocd-metrics";
              "app.kubernetes.io/component" = "application-controller";
            };
            endpoints = [
              {
                port = "http-metrics";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "argocd-server-metrics";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "argocd" ];
            selector.matchLabels = {
              "app.kubernetes.io/instance" = "argocd";
              "app.kubernetes.io/name" = "argocd-server-metrics";
            };
            endpoints = [
              {
                port = "http-metrics";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "argocd-repo-server-metrics";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "argocd" ];
            selector.matchLabels = {
              "app.kubernetes.io/instance" = "argocd";
              "app.kubernetes.io/name" = "argocd-repo-server-metrics";
            };
            endpoints = [
              {
                port = "http-metrics";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }

        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "argocd-applicationset-controller-metrics";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ "argocd" ];
            selector.matchLabels = {
              "app.kubernetes.io/instance" = "argocd";
              "app.kubernetes.io/name" = "argocd-metrics";
              "app.kubernetes.io/component" = "applicationset-controller";
            };
            endpoints = [
              {
                port = "http-metrics";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
              }
            ];
          };
        }
      ];

      # The bootstrap apps' dashboards live here with their scrapes; their
      # GrafanaDashboards resolve the same way as the other app dashboards
      # (./grafana.nix), and `retry` waits for the grafana-operator CRD on a
      # fresh cluster.
      dashboards = [
        (mkDashboard {
          name = "coredns";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/dotdc/grafana-dashboards-kubernetes/v3.3.0/dashboards/k8s-system-coredns.json";
          hash = "sha256-BTjqViRsPjKzuRRK2wmIi/gg2M1bjpZMLVn+SvVBCUk=";
          inputNames = [ "DS_PROMETHEUS" ];
        })
        (mkDashboard {
          name = "argocd";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/argoproj/argo-cd/v3.6.3/examples/dashboard.json";
          hash = "sha256-0lzFqffRx0Ce1VtdYVpbOXdbxuBziaALaanLeMHou9Y=";
        })
      ];
    in
    {
      applications.monitoring-apps = {
        inherit namespace;
        syncPolicy = {
          inherit retry;
        };
        yamls = map builtins.toJSON (objects ++ dashboards);
      };
    };
}
