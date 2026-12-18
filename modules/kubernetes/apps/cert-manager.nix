# cert-manager: TLS certificates for what the cluster serves, from Let's
# Encrypt by DNS-01 against Cloudflare. First consumer: the `shamrock` Ceph
# object store at s3.shamrock.systems (./rook-ceph.nix).
#
# Two aspects, because the concern touches both sides:
#
#   cert-manager       (k8s, day-2, Argo CD) the chart and one ClusterIssuer,
#                      `letsencrypt`.
#   cert-manager-node  (nixos, on every node) the Cloudflare token as the
#                      Secret the issuer reads, written by
#                      kubernetes-bootstrap from sops (../node/bootstrap.nix).
#                      It is the token the API server's own certificate
#                      already uses (acme/cloudflare-dns-token, scoped to DNS
#                      edits in shamrock.systems; ../node/control-plane.nix),
#                      so there is one credential to rotate, not two.
#
# DNS-01 propagation checks go to Cloudflare's public resolvers, never the
# cluster's: pods resolve through greennet's bind, whose RPZ answers some
# public names (s3.shamrock.systems and its wildcard) with an
# internal address, and the wildcard would answer `_acme-challenge.s3...`
# too, so the self-check would never see the TXT record. That holds only
# outside the mesh: cert-manager's namespace is ambient, and ztunnel
# captures every port-53 query, whatever its address, and resolves it
# through CoreDNS and greennet anyway (2026-12-03). So greennet's RPZ
# exempts `_acme-challenge.` under every wildcard override
# (../../aspects/router/dns.nix), which keeps the check working either way.
#
# That exemption can't cover names inside a zone greennet serves itself:
# for OpenBao's bao.lan.shamrock.systems (./openbao.nix) greennet answered
# the challenge's TXT with NXDOMAIN from its internal lan.shamrock.systems,
# and the check waited forever with the record already public (2026-12-09).
# So the check goes to Cloudflare's resolvers over DNS-over-HTTPS: ztunnel
# only takes port 53, so these queries really leave the cluster.
#
# No ACME contact email, like the API certificate's: Let's Encrypt no longer
# sends expiry mail, and an address here would only be another place it is
# published.
#
# Monitoring: the chart's `prometheus.servicemonitor.enabled` creates one
# ServiceMonitor in `cert-manager`, selecting the controller, webhook and
# cainjector Services by their labels and scraping `targetPort: http-metrics`
# (9402), path /metrics. Enabling it also makes the chart drop the
# `prometheus.io/*` pod annotations it adds when neither monitor is enabled,
# so the cluster-wide annotation VMPodScrape stops scraping them as the pods
# roll. `prometheus.podmonitor` stays disabled (the chart rejects both).
# cert-manager is ambient with no NetworkPolicy (the chart's
# `networkPolicy.enabled` defaults false) and no AuthorizationPolicy, so
# VMAgent needs no extra policy. The app's existing sync retry also covers the
# ServiceMonitor needing the day-2 prometheus-operator CRDs
# (./victoria-metrics.nix) on a fresh cluster.
#
# Alerts (VMRule `cert-manager` in `monitoring`, for ./alerting.nix):
# CertificateExpiring at 14 days left (warning) and 3 days (critical):
# Let's Encrypt certificates renew at 30 days left, so 14 means renewal has
# been failing for two weeks; CertificateNotReady after 30 minutes. The
# ServiceMonitor keeps the target's labels, so a Certificate's own namespace
# arrives as `exported_namespace`. No upstream-maintained PrometheusRule
# ships with cert-manager (its docs point at a community mixin), and no
# upstream Grafana dashboard is pinned for the same reason; these certificate
# alerts are the app's own.
#
# Version: v1.21.3 (newest stable on 2026-12-02). Its CRDs come with the
# chart (crds.enabled); crds.keep leaves them in place if the app is ever
# removed, so Certificates are not deleted with it.
{
  den.aspects.cert-manager.k8s =
    { lib, pkgs, ... }:
    let
      version = "v1.21.3";
      rules = import ./_alert-rules.nix { inherit lib pkgs; };
      certificate = "{{ or $labels.exported_namespace $labels.namespace }}/{{ $labels.name }}";
      checkFirst = "`kubectl -n <namespace> describe certificate <name>` and its newest CertificateRequest, Order and Challenge, then the cert-manager controller's logs (Grafana > Explore > VictoriaLogs, {kubernetes.pod_namespace=\"cert-manager\"}).";
      expiring = severity: days: {
        name = "CertificateExpiring";
        expr = "certmanager_certificate_expiration_timestamp_seconds - time() < ${toString days} * 86400";
        for = "1h";
        inherit severity;
        summary = "Certificate ${certificate} expires in under ${toString days} days";
        description = "It expires {{ $value | humanizeDuration }} from now; cert-manager renews at 30 days left, so renewal is failing. Check first: ${checkFirst}";
      };
      vmRule = rules.vmRule "cert-manager" [
        {
          name = "cert-manager";
          rules = [
            (rules.alert (expiring "warning" 14))
            (rules.alert (expiring "critical" 3))
            (rules.alert {
              name = "CertificateNotReady";
              expr = ''max by (name, exported_namespace, namespace) (certmanager_certificate_ready_status{condition=~"False|Unknown"}) == 1'';
              for = "30m";
              severity = "warning";
              summary = "Certificate ${certificate} is not Ready";
              description = "Its Ready condition has been False or Unknown for 30 minutes, so the Secret it should fill is missing or stale. Check first: ${checkFirst}";
            })
          ];
        }
      ];
    in
    {
      applications.cert-manager = {
        namespace = "cert-manager";
        createNamespace = true;
        # In the Istio ambient mesh (./istio.nix).
        resources.namespaces.cert-manager.metadata.labels."istio.io/dataplane-mode" = "ambient";

        # The CRDs are too large for client-side apply's last-applied
        # annotation; the ClusterIssuer below is a kind the same sync brings,
        # and the chart's ServiceMonitor needs the day-2 prometheus-operator
        # CRD from ./victoria-metrics.nix, so a first sync fails them until
        # those CRDs are served and the retry lands them.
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

        helm.releases.cert-manager = {
          chart = pkgs.fetchurl {
            url = "https://charts.jetstack.io/charts/cert-manager-${version}.tgz";
            hash = "sha256-nsZ5OLKYHYszOvYbP89T4mtPb13rfM2j3k6hFrs3Ohc=";
          };
          values = {
            crds = {
              enabled = true;
              keep = true;
            };
            # See the header.
            dns01RecursiveNameservers = "https://1.1.1.1/dns-query,https://1.0.0.1/dns-query";
            dns01RecursiveNameserversOnly = true;
            # A Helm post-install hook that only proves the webhook answers;
            # Argo's health checks already say as much.
            startupapicheck.enabled = false;
            # One ServiceMonitor for controller, webhook and cainjector; see
            # the header. PodMonitor stays off (mutually exclusive).
            prometheus.servicemonitor.enabled = true;
            prometheus.podmonitor.enabled = false;
          };
        };

        # nixidy has no types for cert-manager's kinds.
        yamls = [
          (builtins.toJSON {
            apiVersion = "cert-manager.io/v1";
            kind = "ClusterIssuer";
            metadata = {
              name = "letsencrypt";
              annotations = {
                "argocd.argoproj.io/sync-wave" = "1";
                "argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
              };
            };
            spec.acme = {
              server = "https://acme-v02.api.letsencrypt.org/directory";
              privateKeySecretRef.name = "letsencrypt-account";
              solvers = [
                {
                  dns01.cloudflare.apiTokenSecretRef = {
                    name = "cloudflare-dns-token";
                    key = "api-token";
                  };
                  selector.dnsZones = [ "shamrock.systems" ];
                }
              ];
            };
          })
          (builtins.toJSON vmRule)
        ];
      };
    };

  den.aspects.cert-manager-node.nixos =
    { config, ... }:
    {
      shamrock.kubernetes.bootstrapSecrets."cert-manager/cloudflare-dns-token".files.api-token =
        config.sops.secrets."acme/cloudflare-dns-token".path;
    };
}
