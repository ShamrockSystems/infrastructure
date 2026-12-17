# monitoring-dandelion0 -- dandelion0's GPU, disk and LLM-server metrics,
# exported on loopback and scraped by the host's vmagent
# (../monitoring-agent.nix), plus the GPU and SMART dashboards on the
# hellebore cluster (a k8s aspect, included by kubernetes/hellebore.nix).
#
#   nvidia_gpu_exporter   127.0.0.1:9835  nvidia-smi based (works on Pascal);
#                                          AUTO fields include
#                                          clocks_event_reasons.hw_power_brake_slowdown
#                                          and .active, which show the P40 B30
#                                          power-brake (0x80) the llama-server
#                                          header warns about.
#   smartctl_exporter     127.0.0.1:9633  discovers the SMR HDD and the NVMe
#                                          (and the root SSD) with smartctl.
#   LiteLLM               127.0.0.1:8080/metrics
#                                          services/llm-gateway.nix turns on
#                                          the `prometheus` callback; the
#                                          endpoint stays behind the master key.
#   llama-qwen4           127.0.0.1:8084/metrics
#                                          the default llama.cpp unit (Qwen4
#                                          on the P4000) runs with --metrics
#                                          (services/llama-server.nix); every
#                                          llama unit gets the flag, so a
#                                          by-hand unit exposes it too when
#                                          started on its own port.
#   strata                127.0.0.1:8081/metrics/prometheus
#                                          Strata's Prometheus text endpoint
#                                          (vLLM metric names plus strata:*),
#                                          behind the API key.
#
# The shared llama-server/api-key is the API key for LiteLLM's /metrics and
# Strata's /metrics/prometheus, and the llama-server --api-key-file. vmagent
# gets it through a systemd credential (not a world-readable path and not in
# the Nix store), and the scrape configs name the credential file. Strata's
# unit is unchanged, so deploying this does not restart strata-flash-next.
{ den, ... }:
{
  den.aspects.monitoring-dandelion0.nixos =
    { config, ... }:
    let
      apiKey = config.sops.secrets."llama-server/api-key".path;
      tokenFile = "/run/credentials/vmagent.service/llama-api-key";
    in
    {
      services.prometheus.exporters = {
        nvidia-gpu = {
          enable = true;
          listenAddress = "127.0.0.1";
          openFirewall = false;
        };
        smartctl = {
          enable = true;
          listenAddress = "127.0.0.1";
          openFirewall = false;
        };
      };

      systemd.services.vmagent.serviceConfig.LoadCredential = [
        "llama-api-key:${apiKey}"
      ];

      shamrock.monitoring.scrapes = {
        nvidia-gpu.port = 9835;
        smartctl.port = 9633;
        litellm = {
          port = 8080;
          path = "/metrics";
          bearerTokenFile = tokenFile;
        };
        llama-qwen4 = {
          port = 8084;
          path = "/metrics";
          bearerTokenFile = tokenFile;
        };
        strata = {
          port = 8081;
          path = "/metrics/prometheus";
          bearerTokenFile = tokenFile;
        };
      };
    };

  # The dashboards live beside the exporters that produce their metrics, but
  # GrafanaDashboard is a cluster (k8s) object, so this is a separate aspect
  # included by the hellebore cluster.
  den.aspects.monitoring-dandelion0-dashboards.k8s =
    { pkgs, ... }:
    let
      mkDashboard = import ../kubernetes/apps/_grafana-dashboard.nix { inherit pkgs; };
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
          (builtins.toJSON (mkDashboard {
            name = "nvidia-gpu";
            folder = "Hosts";
            url = "https://raw.githubusercontent.com/utkuozdemir/nvidia_gpu_exporter/v1.4.1/grafana/dashboard.json";
            hash = "sha256-0qQ+nVYZ9skOsGhpIFbTtxSkYxe7yRv6WF/56/lbgpw=";
            inputNames = [ "DS_PROMETHEUS" ];
          }))
          (builtins.toJSON (mkDashboard {
            name = "smartctl";
            folder = "Hosts";
            url = "https://grafana.com/api/dashboards/22381/revisions/1/download";
            hash = "sha256-E1f+UvVNxg9DsvkLIsUwIqfFm5K+Wd4kKIg+8h1uxpg=";
            inputNames = [ "DS_VICTORIAMETRICS" ];
          }))
        ];
      };
    };
}
