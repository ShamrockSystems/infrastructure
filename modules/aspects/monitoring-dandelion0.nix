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
#
# Rules (VMRule `gpu-and-disks`, beside the dashboards, for VMAlert):
#   - Memory: dandelion0 is exempt from the stock 90% NodeMemoryHighUtilization
#     (../monitoring-agent.nix): its models live in RAM and keep it at 92-93%
#     by design. These fire on pressure instead. Baseline over the 7 days to
#     2026-12-20: available never below 8.4 GiB, swap-out at most 1.2
#     pages/s, no OOM kill. DandelionMemoryLow (available below 4 GiB for 10
#     minutes; loading another model on top is the usual cause),
#     DandelionSwapping (swap-out above 256 pages/s, 1 MiB/s, for 10
#     minutes; inference slows to a crawl) and DandelionOomKill (any OOM kill,
#     which on this host usually takes out an inference server).
#   - GPUPowerBrake: bit 0x80 (HW power brake slowdown, PCIe PWRBRK#, pin
#     B30) in `clocks_event_reasons.active`, or the exporter's own
#     `hw_power_brake_slowdown` flag, on any GPU. The board asserts it and
#     the P40s have Kapton tape over the pin (docs/estate/dandelion0.md);
#     when it comes back, P40 throughput falls to about a quarter while
#     nvidia-smi's clock readings look normal. The metric name prefix is
#     matched for `clocks_event_reasons` and the older
#     `clocks_throttle_reasons`, whichever the driver reports.
#   - SMART, on every host that runs smartctl_exporter (dandelion0's SMR
#     HDD, NVMe and root SSD; the hellebores' boot NVMe): overall health
#     failed, an NVMe critical warning, and media errors or reallocated,
#     pending or uncorrectable sectors growing. The Ceph OSD disks are
#     Ceph's (devicehealth and Rook's rules), not here.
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
    { lib, pkgs, ... }:
    let
      mkDashboard = import ../kubernetes/apps/_grafana-dashboard.nix { inherit pkgs; };
      rules = import ../kubernetes/apps/_alert-rules.nix { inherit lib pkgs; };
      reasons = kind: ''{__name__=~"nvidia_smi_clocks_(event|throttle)_reasons_${kind}"}'';

      vmRule = rules.vmRule "gpu-and-disks" [
        {
          name = "dandelion0-memory";
          rules = [
            (rules.alert {
              name = "DandelionMemoryLow";
              expr = ''node_memory_MemAvailable_bytes{job="node",host="dandelion0"} < 4 * 2^30'';
              for = "10m";
              severity = "warning";
              summary = "dandelion0 has under 4 GiB of memory available";
              description = "MemAvailable is {{ $value | humanize1024 }}B (normally 8-10 GiB with Strata and Qwen4 loaded): the next allocation may swap or OOM-kill an inference server. Check first: `ssh dandelion0 'ps -eo rss,comm --sort=-rss | head'` for a by-hand llama unit loaded on top of the defaults (docs/estate/dandelion0.md, Hazards).";
            })
            (rules.alert {
              name = "DandelionSwapping";
              expr = ''rate(node_vmstat_pswpout{job="node",host="dandelion0"}[5m]) > 256'';
              for = "10m";
              severity = "warning";
              summary = "dandelion0 is swapping out";
              description = "{{ $value | humanize }} pages/s have gone to swap for 10 minutes (normally about 0): model weights or KV cache are being paged and inference will crawl. Check first: `ssh dandelion0 'free -g; ps -eo rss,comm --sort=-rss | head'`.";
            })
            (rules.alert {
              name = "DandelionOomKill";
              expr = ''increase(node_vmstat_oom_kill{job="node",host="dandelion0"}[10m]) > 0'';
              severity = "warning";
              summary = "The kernel OOM-killed a process on dandelion0";
              description = "{{ $value }} OOM kill(s) in the last 10 minutes; on this host the victim is usually an inference server. Check first: `ssh dandelion0 'journalctl -k -g \"Out of memory\" --since -1h'`, then `systemctl --failed`.";
            })
          ];
        }
        {
          name = "gpu";
          rules = [
            (rules.alert {
              name = "GPUPowerBrake";
              # bitmap_and drops the name; join gpu_info for the card's name.
              expr = ''
                max by (host, uuid) (
                  (bitmap_and(${reasons "active"}, 128) > 0)
                  or (${reasons "hw_power_brake_slowdown"} == 1)
                )
                * on (host, uuid) group_left (name) nvidia_smi_gpu_info
              '';
              for = "2m";
              severity = "warning";
              summary = "{{ $labels.name }} on {{ $labels.host }} is held by the PCIe power brake (0x80)";
              description = "clocks_event_reasons has bit 0x80 (HW power brake slowdown) set on GPU {{ $labels.uuid }}: the board is asserting PWRBRK# (PCIe pin B30) and the card runs at about a quarter of its speed. Check first: the Kapton tape over pin B30 on that card (docs/estate/dandelion0.md), then `nvidia-smi -q -d PERFORMANCE` on {{ $labels.host }}.";
            })
          ];
        }
        {
          name = "smart";
          rules = [
            (rules.alert {
              name = "SmartDeviceFailing";
              expr = "smartctl_device_smart_status != 1";
              for = "10m";
              severity = "critical";
              summary = "SMART health check failed for {{ $labels.device }} on {{ $labels.host }}";
              description = "The drive reports that its overall SMART self-assessment failed: it predicts its own failure. Check first: `sudo smartctl -a {{ $labels.device }}` on {{ $labels.host }}, and whether what is on it is backed up, then plan the replacement.";
            })
            (rules.alert {
              name = "SmartNvmeCriticalWarning";
              expr = "smartctl_device_critical_warning > 0";
              for = "10m";
              severity = "warning";
              summary = "NVMe {{ $labels.device }} on {{ $labels.host }} reports a critical warning";
              description = "The NVMe critical-warning bitmap is {{ $value }} (spare below threshold, temperature, reliability degraded, read-only or volatile memory backup failed). Check first: `sudo smartctl -a {{ $labels.device }}` on {{ $labels.host }} (Critical Warning, Available Spare, Percentage Used, Temperature).";
            })
            (rules.alert {
              name = "SmartDeviceErrorsGrowing";
              expr = ''
                increase(smartctl_device_media_errors[1h]) > 0
                or increase(smartctl_device_attribute{attribute_value_type="raw",attribute_name=~"Reallocated_Sector_Ct|Current_Pending_Sector|Offline_Uncorrectable|Reported_Uncorrect"}[1h]) > 0
              '';
              severity = "warning";
              summary = "{{ $labels.device }} on {{ $labels.host }} is accumulating bad sectors or media errors";
              description = "A media-error or bad-sector counter ({{ $labels.attribute_name }}) grew in the last hour; one bad block is wear, a growing count is a failing drive. Check first: `sudo smartctl -a {{ $labels.device }}` on {{ $labels.host }} and the SMART dashboard (Grafana > Hosts) for the trend.";
            })
          ];
        }
      ];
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
          (builtins.toJSON vmRule)
        ];
      };
    };
}
