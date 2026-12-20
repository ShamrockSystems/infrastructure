# monitoring-hellebore -- the hellebore nodes' control-plane, containerd and
# boot-disk metrics, exported on loopback and scraped by the host's vmagent
# (../monitoring-agent.nix), plus the etcd dashboard and etcd mixin alert
# rules on the hellebore cluster (a k8s aspect, included by
# kubernetes/hellebore.nix).
#
# etcd already listens on http://127.0.0.1:2381 (kubernetes/node/control-plane.nix),
# so it needs no new change and does not restart on deploy. The
# controller-manager (127.0.0.1:10257) and scheduler (127.0.0.1:10259) serve
# HTTPS with authentication and authorization:
#
#   Serving side: each serves a certificate issued from the cluster CA for
#   127.0.0.1 (kubernetes/node/pki.nix: control-plane-metrics.{crt,key}) and
#   the scheduler also trusts the cluster CA for client certificates, as the
#   controller-manager already did.
#
#   Client side: vmagent presents a dedicated client certificate,
#   metrics-reader.{crt,key}, issued from the cluster CA with
#   O=system:monitoring and CN=shamrock-metrics-reader. Kubernetes' built-in
#   system:monitoring ClusterRole is bound to that group by default and grants
#   GET only on /metrics, /metrics/slis, the health endpoints and
#   nodes/metrics -- enough for both components' /metrics, and far less than
#   the admin, super-admin, controller-manager or scheduler kubeconfigs. No
#   new RBAC objects are needed and no kubeconfig/secret is copied for the
#   scrape.
#
# vmagent gets the CA, client cert and key as systemd credentials (root-only
# files under /var/lib/kubernetes/pki stay private); kubernetes-pki.service
# runs first and restarts controller-manager/scheduler/vmagent when it
# re-issues the metrics certificates.
#
# containerd metrics are enabled on 127.0.0.1:1338 (top-level [metrics] in
# containerd.toml); this changes containerd's config, so containerd restarts
# on deploy. containerd serves them at /v1/metrics, not /metrics (which
# answers 404; the scrape was down until 2026-12-20). smartctl watches only the boot NVMe (`host.hellebore.nvme`, from
# modules/hosts.nix); the SAS OSD disks are already sampled by Ceph's
# devicehealth.
#
# etcd dashboard and rules are rendered from etcd v3.6.16's own
# contrib/mixin (the same version the cluster runs) with jsonnet and pinned
# grafonnet v10.0.0, then rewritten to the VictoriaMetrics datasource plugin.
{ den, ... }:
{
  den.aspects.monitoring-hellebore.includes = [
    (
      { host, ... }:
      {
        nixos =
          { config, ... }:
          let
            facts = config.shamrock.kubernetes.facts;
            pki = facts.pki;
          in
          {
            # containerd's Prometheus endpoint on loopback.
            virtualisation.containerd.settings.metrics = {
              address = "127.0.0.1:1338";
              grpc_histogram = false;
            };

            # Only the boot NVMe; the SAS OSD disks are Ceph devicehealth's.
            services.prometheus.exporters.smartctl = {
              enable = true;
              listenAddress = "127.0.0.1";
              openFirewall = false;
              devices = [ "/dev/disk/by-id/${host.hellebore.nvme}" ];
            };

            # The credentials directory is populated before vmagent starts;
            # without ordering LoadCredential= would fail when pki.service has
            # not created the files yet (first boot or renewal).
            systemd.services.vmagent = {
              after = [ "kubernetes-pki.service" ];
              wants = [ "kubernetes-pki.service" ];
              serviceConfig.LoadCredential = [
                "kubernetes-ca.crt:${pki}/ca.crt"
                "metrics-client.crt:${pki}/metrics-reader.crt"
                "metrics-client.key:${pki}/metrics-reader.key"
              ];
            };

            shamrock.monitoring.scrapes = {
              etcd.port = 2381;
              kube-controller-manager = {
                port = 10257;
                scheme = "https";
                tls = {
                  caFile = "/run/credentials/vmagent.service/kubernetes-ca.crt";
                  certFile = "/run/credentials/vmagent.service/metrics-client.crt";
                  keyFile = "/run/credentials/vmagent.service/metrics-client.key";
                };
              };
              kube-scheduler = {
                port = 10259;
                scheme = "https";
                tls = {
                  caFile = "/run/credentials/vmagent.service/kubernetes-ca.crt";
                  certFile = "/run/credentials/vmagent.service/metrics-client.crt";
                  keyFile = "/run/credentials/vmagent.service/metrics-client.key";
                };
              };
              containerd = {
                port = 1338;
                path = "/v1/metrics";
              };
              smartctl.port = 9633;
            };
          };
      }
    )
  ];

  # The etcd mixin (dashboard + alert rules) and dashboard live beside the
  # control-plane scrape, as a cluster (k8s) aspect.
  den.aspects.monitoring-hellebore-dashboards.k8s =
    { lib, pkgs, ... }:
    let
      mkDashboard = import ../kubernetes/apps/_grafana-dashboard.nix { inherit pkgs; };

      # etcd v3.6.16 and the grafonnet commit its jsonnetfile.lock.json pins.
      etcdSrc = pkgs.fetchurl {
        url = "https://github.com/etcd-io/etcd/archive/refs/tags/v3.6.16.tar.gz";
        hash = "sha256-uX7+XYsWRy4kNLUxYf7uaSefbrALC5/6STNGxT29vzk=";
      };
      grafonnetSrc = pkgs.fetchurl {
        url = "https://github.com/grafana/grafonnet/archive/e85299323fd8808187d30865cc5c7a38a347399a.tar.gz";
        hash = "sha256-3Hr/a8hvo7fArBBGeVkSEzhMs08Z46S4PAsIVBkFZqI=";
      };
      etcdMixin = pkgs.runCommand "etcd-mixin-v3.6.16" { nativeBuildInputs = [ pkgs.jsonnet ]; } ''
        mkdir -p work/vendor/github.com/grafana/grafonnet/gen $out
        tar -xzf ${etcdSrc} -C work
        tar -xzf ${grafonnetSrc} -C work
        ln -s "$PWD/work/grafonnet-e85299323fd8808187d30865cc5c7a38a347399a/gen/grafonnet-v10.0.0" \
          work/vendor/github.com/grafana/grafonnet/gen/grafonnet-v10.0.0
        cd work/etcd-3.6.16/contrib/mixin
        jsonnet -J "$PWD/../../../vendor" -e '(import "mixin.libsonnet").grafanaDashboards["etcd.json"]' \
          > $out/etcd.json
        jsonnet -J "$PWD/../../../vendor" -e '(import "mixin.libsonnet").prometheusAlerts' \
          > $out/rules.json
      '';
      etcdRules = lib.importJSON "${etcdMixin}/rules.json";
      etcdDashboard = mkDashboard {
        name = "etcd";
        folder = "Kubernetes";
        source = "${etcdMixin}/etcd.json";
      };
      etcdVmRule = {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMRule";
        metadata = {
          name = "etcd";
          namespace = "monitoring";
        };
        spec.groups =
          (import ../kubernetes/apps/_alert-rules.nix { inherit lib pkgs; }).withCheckFirst
            "`ssh <node> systemctl status etcd` and its journal on the node in `instance`, then the etcd dashboard (Grafana > Kubernetes)."
            etcdRules.groups;
      };
    in
    {
      applications.host-metrics = {
        namespace = "monitoring";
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
        yamls = [
          (builtins.toJSON etcdDashboard)
          (builtins.toJSON etcdVmRule)
        ];
      };
    };
}
