# monitoring-router -- greennet's own router services, exported on loopback
# and scraped by the host's vmagent (../monitoring-agent.nix).
#
# Nothing here opens a port: every exporter listens on 127.0.0.1, greennet's
# input chain and networkd stay untouched, and kernel/userspace reads stay
# local (Kea's control socket, bind's statistics channel, chrony's Unix
# socket, FRR's Unix sockets, WireGuard's netlink dump).
#
# Kea only listens on its control socket once dhcp4.settings asks for it; the
# socket lives in /run/kea, the same RuntimeDirectory Kea owns. bind's
# statistics-channels block is local-only (127.0.0.1:8053, allow localhost)
# and is merged with the RPZ/options in router/dns.nix. FRR runs only bgpd
# (router/bgp.nix), so the exporter's bgp6 collector is on and bfd/ospf are
# off; collecting missing daemons would only record failed collectors.
#
# The greennet tunnel's cloudflared --metrics listener is registered beside
# the service that runs it (services/greennet-tunnel.nix).
#
# nftables named counters are deliberately not exported: nixpkgs has no
# nftables exporter and the router has no named counters today (optional in
# INFRA-11).
#
# wan-failover (router/failover.nix) writes its probe/state metrics to
# /run/wan-failover/wan_failover.prom, read by node_exporter's textfile
# collector. Its VMRule alerts and Internet Status Grafana dashboard live in
# the `monitoring-router-dashboards` k8s aspect below (included by
# kubernetes/hellebore.nix).
{ den, ipam, ... }:
{
  den.aspects.monitoring-router.nixos = {
    # Read wan-failover's textfile metrics without adding another exporter.
    services.prometheus.exporters.node = {
      enabledCollectors = [ "textfile" ];
      extraFlags = [ "--collector.textfile.directory=/run/wan-failover" ];
    };

    # Kea's control socket, so kea_exporter can read its counters over Unix.
    services.kea.dhcp4.settings.control-socket = {
      socket-type = "unix";
      socket-name = "/run/kea/dhcp4.sock";
    };

    # bind's XML statistics endpoint on loopback only.
    services.bind.extraConfig = ''
      statistics-channels {
        inet 127.0.0.1 port 8053 allow { localhost; };
      };
    '';

    services.prometheus.exporters = {
      kea = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
        # Run as Kea's own static user/group so the control socket's 0700
        # permissions can be satisfied without opening /run/kea.
        user = "kea";
        group = "kea";
        targets = [ "/run/kea/dhcp4.sock" ];
      };
      bind = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
        bindURI = "http://127.0.0.1:8053/";
      };
      chrony = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
      };
      frr = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
        enabledCollectors = [ "bgp6" ];
        disabledCollectors = [
          "bfd"
          "ospf"
        ];
      };
      wireguard = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
      };
    };

    shamrock.monitoring.scrapes = {
      kea.port = 9547;
      bind.port = 9119;
      chrony.port = 9123;
      frr.port = 9342;
      wireguard.port = 9586;
    };
  };

  den.aspects.monitoring-router-dashboards.k8s =
    { lib, pkgs, ... }:
    let
      rules = import ../kubernetes/apps/_alert-rules.nix { inherit lib pkgs; };
      primaryIf = ipam.wan.interface;
      backupIf = ipam.wan.backupInterface;
      vmDs = {
        type = "victoriametrics-metrics-datasource";
        uid = "victoriametrics";
      };

      internetVmRule = rules.vmRule "internet" [
        {
          name = "wan-failover";
          rules = [
            (rules.alert {
              name = "WanFailoverActive";
              expr = ''greennet_wan_failover_active{host="greennet"} == 1'';
              severity = "warning";
              summary = "greennet failed over from Fios (${primaryIf}) to Andrena (${backupIf})";
              description = "Primary WAN ${primaryIf} failed health probes and greennet is routing IPv4 egress over ${backupIf} (IPv4-only; IPv6 default set unreachable). Check first: `ssh greennet journalctl -u wan-failover -n 50` and the Internet Status dashboard in Grafana's Network folder.";
            })
            (rules.alert {
              name = "WanPrimaryDown";
              expr = ''greennet_wan_up{host="greennet",role="primary"} == 0'';
              for = "2m";
              severity = "warning";
              summary = "Fios primary WAN (${primaryIf}) is failing reachability probes";
              description = "No probe target (1.1.1.1, 8.8.8.8, 9.9.9.9) replied on ${primaryIf} for 2 minutes. Check first: `ssh greennet 'journalctl -u wan-failover -n 50; networkctl status ${primaryIf}'` and the Fios ONT.";
            })
            (rules.alert {
              name = "WanBackupDown";
              expr = ''greennet_wan_up{host="greennet",role="backup"} == 0 and on(host) rate(node_network_receive_bytes_total{job="node",host="greennet",device="${backupIf}"}[1m]) < 100000'';
              for = "5m";
              severity = "warning";
              summary = "Andrena backup WAN (${backupIf}) is failing reachability probes";
              description = "No probe target (1.1.1.1, 8.8.8.8, 9.9.9.9) replied on ${backupIf} for 5 minutes while RX traffic stayed under 100 KiB/s; automatic failover is unavailable if Fios drops. Check first: `ssh greennet 'journalctl -u wan-failover -n 50; networkctl status ${backupIf}'` and the UniFi AP / PoE injector cabling.";
            })
            (rules.alert {
              name = "WanBothDown";
              expr = ''greennet_wan_up{host="greennet",role="primary"} == 0 and on(host) greennet_wan_up{host="greennet",role="backup"} == 0 and on(host) rate(node_network_receive_bytes_total{job="node",host="greennet",device="${backupIf}"}[1m]) < 100000'';
              for = "3m";
              severity = "critical";
              summary = "Both WAN links (${primaryIf} and ${backupIf}) are down on greennet";
              description = "Neither Fios nor Andrena answered any probe target for 3 minutes while backup RX traffic stayed under 100 KiB/s. Check first: `ssh greennet 'journalctl -u wan-failover -n 50; ip route; networkctl list'`.";
            })
            (rules.alert {
              name = "WanFailoverFlapping";
              expr = ''increase(greennet_wan_switches_total{host="greennet"}[15m]) >= 4'';
              severity = "warning";
              summary = "greennet WAN failover switched {{ $value }} times in 15 minutes";
              description = "Repeated failover/failback transitions between ${primaryIf} and ${backupIf} indicate an unstable primary link. Check first: `ssh greennet journalctl -u wan-failover --since -1h` and the Internet Status dashboard in Grafana's Network folder.";
            })
            (rules.alert {
              name = "WanFailoverMetricsStale";
              expr = ''absent(greennet_wan_failover_active{host="greennet"})'';
              for = "5m";
              severity = "warning";
              summary = "wan-failover metrics are missing on greennet";
              description = "node_exporter is not exporting greennet_wan_failover_active from /run/wan-failover/wan_failover.prom. Check first: `ssh greennet 'systemctl status wan-failover; ls -la /run/wan-failover'`.";
            })
            (rules.alert {
              name = "WanCarrierDown";
              expr = ''node_network_carrier{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"} == 0'';
              for = "1m";
              severity = "warning";
              summary = "Ethernet carrier lost on greennet WAN interface {{ $labels.device }}";
              description = "Physical link carrier dropped on {{ $labels.device }} for 1 minute. Check first: `ssh greennet 'networkctl status {{ $labels.device }}'` and the cable/ONT/PoE injector.";
            })
          ];
        }
      ];

      statPanel =
        {
          id,
          title,
          x,
          y,
          w ? 4,
          h ? 4,
          expr,
          mappings ? [ ],
          unit ? "none",
          colorMode ? "background",
          thresholds ? [
            {
              color = "green";
              value = null;
            }
          ],
        }:
        {
          inherit id title;
          type = "stat";
          datasource = vmDs;
          gridPos = {
            inherit
              x
              y
              w
              h
              ;
          };
          targets = [
            {
              refId = "A";
              datasource = vmDs;
              inherit expr;
              instant = true;
            }
          ];
          fieldConfig = {
            defaults = {
              inherit unit mappings;
              thresholds = {
                mode = "absolute";
                steps = thresholds;
              };
            };
            overrides = [ ];
          };
          options = {
            inherit colorMode;
            graphMode = "none";
            justifyMode = "center";
            reduceOptions = {
              calcs = [ "lastNotNull" ];
              fields = "";
              values = false;
            };
            textMode = "value";
          };
        };

      tsPanel =
        {
          id,
          title,
          x,
          y,
          w ? 12,
          h ? 8,
          targets,
          unit ? "short",
          min ? null,
          max ? null,
          lineInterpolation ? "linear",
        }:
        {
          inherit id title;
          type = "timeseries";
          datasource = vmDs;
          gridPos = {
            inherit
              x
              y
              w
              h
              ;
          };
          targets = lib.imap0 (i: t: {
            refId = lib.elemAt [
              "A"
              "B"
              "C"
              "D"
              "E"
              "F"
            ] i;
            datasource = vmDs;
            expr = t.expr;
            legendFormat = t.legend;
          }) targets;
          fieldConfig = {
            defaults = {
              inherit unit;
              custom = {
                drawStyle = "line";
                inherit lineInterpolation;
                lineWidth = 2;
                fillOpacity = 10;
                showPoints = "never";
              };
            }
            // lib.optionalAttrs (min != null) { inherit min; }
            // lib.optionalAttrs (max != null) { inherit max; };
            overrides = [ ];
          };
          options = {
            legend = {
              displayMode = "list";
              placement = "bottom";
            };
            tooltip = {
              mode = "multi";
              sort = "none";
            };
          };
        };

      upMappings = [
        {
          type = "value";
          options = {
            "0" = {
              text = "DOWN";
              color = "red";
            };
            "1" = {
              text = "UP";
              color = "green";
            };
          };
        }
      ];

      internetDashboard = {
        apiVersion = "grafana.integreatly.org/v1beta1";
        kind = "GrafanaDashboard";
        metadata = {
          name = "internet-status";
          namespace = "monitoring";
          annotations."argocd.argoproj.io/sync-wave" = "1";
        };
        spec = {
          instanceSelector.matchLabels.dashboards = "grafana";
          folder = "Network";
          json = builtins.toJSON {
            uid = "shamrock-internet-status";
            title = "Internet Status";
            schemaVersion = 39;
            refresh = "30s";
            time = {
              from = "now-6h";
              to = "now";
            };
            tags = [
              "greennet"
              "wan"
              "network"
            ];
            panels = [
              (statPanel {
                id = 1;
                title = "Active WAN";
                x = 0;
                y = 0;
                expr = ''greennet_wan_failover_active{host="greennet"}'';
                mappings = [
                  {
                    type = "value";
                    options = {
                      "0" = {
                        text = "Fios (Primary)";
                        color = "green";
                      };
                      "1" = {
                        text = "Andrena (Backup)";
                        color = "orange";
                      };
                    };
                  }
                ];
              })
              (statPanel {
                id = 2;
                title = "Fios (${primaryIf})";
                x = 4;
                y = 0;
                expr = ''greennet_wan_up{host="greennet",role="primary"}'';
                mappings = upMappings;
              })
              (statPanel {
                id = 3;
                title = "Andrena (${backupIf})";
                x = 8;
                y = 0;
                expr = ''greennet_wan_up{host="greennet",role="backup"}'';
                mappings = upMappings;
              })
              (statPanel {
                id = 4;
                title = "IPv6 Override";
                x = 12;
                y = 0;
                expr = ''greennet_wan_ipv6_unreachable_override{host="greennet"}'';
                mappings = [
                  {
                    type = "value";
                    options = {
                      "0" = {
                        text = "Fios IPv6";
                        color = "green";
                      };
                      "1" = {
                        text = "Unreachable (v4)";
                        color = "orange";
                      };
                    };
                  }
                ];
              })
              (statPanel {
                id = 5;
                title = "Failover Switches (24h)";
                x = 16;
                y = 0;
                expr = ''sum(increase(greennet_wan_switches_total{host="greennet"}[24h]))'';
                colorMode = "value";
                thresholds = [
                  {
                    color = "green";
                    value = null;
                  }
                  {
                    color = "orange";
                    value = 1;
                  }
                  {
                    color = "red";
                    value = 4;
                  }
                ];
              })
              (statPanel {
                id = 6;
                title = "Cloudflared HA Conns";
                x = 20;
                y = 0;
                expr = ''cloudflared_tunnel_ha_connections{host="greennet"}'';
                colorMode = "background";
                thresholds = [
                  {
                    color = "red";
                    value = null;
                  }
                  {
                    color = "orange";
                    value = 1;
                  }
                  {
                    color = "green";
                    value = 4;
                  }
                ];
              })
              (tsPanel {
                id = 7;
                title = "WAN Health & Failover State";
                x = 0;
                y = 4;
                w = 24;
                h = 7;
                min = 0;
                max = 1;
                lineInterpolation = "stepAfter";
                targets = [
                  {
                    expr = ''greennet_wan_up{host="greennet",role="primary"}'';
                    legend = "Fios up (${primaryIf})";
                  }
                  {
                    expr = ''greennet_wan_up{host="greennet",role="backup"}'';
                    legend = "Andrena up (${backupIf})";
                  }
                  {
                    expr = ''greennet_wan_probe_ok{host="greennet",role="backup"}'';
                    legend = "Andrena probe tick ok (${backupIf})";
                  }
                  {
                    expr = ''greennet_wan_failover_active{host="greennet"}'';
                    legend = "Failover active (on Andrena)";
                  }
                ];
              })
              (tsPanel {
                id = 8;
                title = "Fios Probe RTT (${primaryIf})";
                x = 0;
                y = 11;
                unit = "s";
                targets = [
                  {
                    expr = ''greennet_wan_probe_rtt_seconds{host="greennet",role="primary"}'';
                    legend = "{{target}}";
                  }
                ];
              })
              (tsPanel {
                id = 9;
                title = "Andrena Probe RTT (${backupIf})";
                x = 12;
                y = 11;
                unit = "s";
                targets = [
                  {
                    expr = ''greennet_wan_probe_rtt_seconds{host="greennet",role="backup"}'';
                    legend = "{{target}}";
                  }
                ];
              })
              (tsPanel {
                id = 10;
                title = "WAN Throughput";
                x = 0;
                y = 19;
                unit = "Bps";
                targets = [
                  {
                    expr = ''rate(node_network_receive_bytes_total{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}[1m])'';
                    legend = "{{device}} RX";
                  }
                  {
                    expr = ''rate(node_network_transmit_bytes_total{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}[1m])'';
                    legend = "{{device}} TX";
                  }
                ];
              })
              (tsPanel {
                id = 11;
                title = "WAN Packet Drops & Errors";
                x = 12;
                y = 19;
                unit = "ops";
                targets = [
                  {
                    expr = ''rate(node_network_receive_errs_total{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}[5m])'';
                    legend = "{{device}} RX err";
                  }
                  {
                    expr = ''rate(node_network_transmit_errs_total{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}[5m])'';
                    legend = "{{device}} TX err";
                  }
                  {
                    expr = ''rate(node_network_receive_drop_total{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}[5m])'';
                    legend = "{{device}} RX drop";
                  }
                  {
                    expr = ''rate(node_network_transmit_drop_total{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}[5m])'';
                    legend = "{{device}} TX drop";
                  }
                ];
              })
              (tsPanel {
                id = 12;
                title = "Failover Streaks & Switch Counters";
                x = 0;
                y = 27;
                h = 7;
                targets = [
                  {
                    expr = ''greennet_wan_consecutive_failures{host="greennet"}'';
                    legend = "Fail streak ({{role}})";
                  }
                  {
                    expr = ''greennet_wan_consecutive_recoveries{host="greennet"}'';
                    legend = "Primary recovery streak";
                  }
                  {
                    expr = ''greennet_wan_switches_total{host="greennet"}'';
                    legend = "Switches to {{to}}";
                  }
                ];
              })
              (tsPanel {
                id = 13;
                title = "Link Carrier, DHCP & Tunnel";
                x = 12;
                y = 27;
                h = 7;
                lineInterpolation = "stepAfter";
                targets = [
                  {
                    expr = ''node_network_carrier{job="node",host="greennet",device=~"${primaryIf}|${backupIf}"}'';
                    legend = "Carrier {{device}}";
                  }
                  {
                    expr = ''greennet_wan_dhcp_present{host="greennet"}'';
                    legend = "DHCP {{interface}}";
                  }
                  {
                    expr = ''cloudflared_tunnel_ha_connections{host="greennet"}'';
                    legend = "Cloudflared HA conns";
                  }
                ];
              })
            ];
          };
        };
      };
    in
    {
      applications.internet-status = {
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
          (builtins.toJSON internetVmRule)
          (builtins.toJSON internetDashboard)
        ];
      };
    };
}
