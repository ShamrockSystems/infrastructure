# Active dual-WAN failover for greennet: Fios (enp1s0f1) primary, Andrena
# (enp4s0f1) backup.
#
# Why active probing instead of route metrics alone: during both Fios outages
# on 2027-01-01 (00:34-00:43 and 00:55-01:07 EST), enp1s0f1 kept its Ethernet
# carrier up and its DHCPv4/DHCPv6 leases valid while silently dropping all
# upstream traffic. networkd's default route metrics (1024 primary, 2048
# backup) never trigger on a silent upstream blackout.
#
# How it works without disturbing networkd's baseline routes:
#   - networkd always keeps Fios (metric 1024) and Andrena (metric 2048) DHCPv4
#     routes in the main table, so boot and daemon crashes remain fail-safe.
#   - Two dedicated policy routing tables (201 = primary, 202 = backup), matched
#     strictly on `oif <iface>` rules, let `ping -I <iface>` probe each uplink
#     independently regardless of which default route is active.
#   - On 3 consecutive failed checks (~30s) when backup is healthy, we install
#     an overriding IPv4 default route via backup at metric 512 (with backup's
#     IP as `src` so greennet's own sockets pick the right source) AND an
#     `unreachable default` IPv6 route at metric 512. Because Andrena is
#     IPv4-only and br-home clients still hold Fios GUAs (plus named has IPv6
#     forwarders), failing IPv6 fast forces immediate fallback to IPv4 instead
#     of blackholing on the dead Fios RA default route (metric 1024).
#   - On 6 consecutive healthy primary checks (~60s), we delete both metric 512
#     overrides to return cleanly to Fios (hysteresis avoids flapping on brief
#     flickers like the 9-second blip at 00:34:38).
#   - Probe targets are three independent anycast resolvers (healthy if any
#     answers), 2 pings per target with a 3s timeout and DSCP CS6 (-Q 0xc0) so
#     probes enter CAKE's Voice tin on egress. Both primary and backup require
#     3 consecutive failed ticks before reporting `greennet_wan_up == 0`
#     (raw single-tick results are exported as `greennet_wan_probe_ok`).
#   - `wan-backup-qos` shapes the 1 Gbps backup port with CAKE (egress + IFB
#     ingress at ipam.wan.backupBandwidth) so downloads queue on greennet
#     instead of filling the MikroTik/UniFi wireless-mesh buffers and stalling
#     probes, DNS, SSH, and cloudflared.
{ ipam, ... }:
{
  den.aspects.router-failover.nixos =
    { pkgs, ... }:
    let
      primaryIf = ipam.wan.interface;
      backupIf = ipam.wan.backupInterface;
      backupDown = ipam.wan.backupBandwidth.download;
      backupUp = ipam.wan.backupBandwidth.upload;
      ifbDev = "ifb-wan-backup";

      qosScript = pkgs.writeShellApplication {
        name = "wan-backup-qos";
        runtimeInputs = with pkgs; [
          iproute2
        ];
        text = ''
          IF=${backupIf}
          IFB=${ifbDev}
          DOWN=${backupDown}
          UP=${backupUp}

          if [ "''${1:-start}" = "stop" ]; then
            tc qdisc del dev "$IF" root 2>/dev/null || true
            tc qdisc del dev "$IF" ingress 2>/dev/null || true
            ip link del dev "$IFB" 2>/dev/null || true
            exit 0
          fi

          # Create IFB device for ingress (download) shaping. `mirred egress
          # redirect` keeps nftables and routing seeing iifname=$IF unchanged.
          if ! ip link show dev "$IFB" >/dev/null 2>&1; then
            ip link add name "$IFB" type ifb
          fi
          ip link set dev "$IFB" up

          # Egress (upload): nat looks through conntrack for per-host fairness;
          # wash clears DSCP on the wire after diffserv4 classifies our CS6 probes.
          tc qdisc replace dev "$IF" root cake \
            bandwidth "$UP" diffserv4 dual-srchost nat wash

          # Ingress (download): redirect into IFB and shape with `ingress` mode
          # so TCP senders back off before the MikroTik/AP downstream queue fills.
          tc qdisc replace dev "$IF" handle ffff: ingress
          tc filter replace dev "$IF" parent ffff: protocol all prio 1 \
            matchall action mirred egress redirect dev "$IFB"
          tc qdisc replace dev "$IFB" root cake \
            bandwidth "$DOWN" diffserv4 dual-dsthost nat wash ingress
        '';
      };

      failoverScript = pkgs.writeShellApplication {
        name = "wan-failover";
        runtimeInputs = with pkgs; [
          coreutils
          gawk
          gnugrep
          iproute2
          iputils
        ];
        text = ''
          PRIMARY_IF=${primaryIf}
          BACKUP_IF=${backupIf}
          PRIMARY_TABLE=201
          BACKUP_TABLE=202
          RULE_PREF_PRIMARY=1001
          RULE_PREF_BACKUP=1002
          OVERRIDE_METRIC=512
          INTERVAL=15
          FAIL_THRESHOLD=3
          BACKUP_FAIL_THRESHOLD=3
          RECOVER_THRESHOLD=4
          PING_COUNT=2
          PING_TIMEOUT=3
          PROBE_TOS=0xc0
          TARGETS=(1.1.1.1 8.8.8.8 9.9.9.9)
          METRICS_DIR=/run/wan-failover
          METRICS_FILE="$METRICS_DIR/wan_failover.prom"

          log() {
            echo "wan-failover: $*"
          }

          ensure_rule() {
            local pref="$1" iface="$2" table="$3"
            if ! ip -4 rule show pref "$pref" | grep -q "oif $iface lookup $table"; then
              ip -4 rule add pref "$pref" oif "$iface" lookup "$table"
            fi
          }

          dhcp_gw() {
            ip -4 route show default dev "$1" proto dhcp 2>/dev/null \
              | awk '/^default via / { print $3; exit }'
          }

          iface_ip() {
            ip -4 addr show dev "$1" scope global 2>/dev/null \
              | awk '/inet / { sub(/\/.*/, "", $2); print $2; exit }'
          }

          iface_subnet() {
            ip -4 route show dev "$1" proto kernel scope link 2>/dev/null \
              | awk '{ print $1; exit }'
          }

          sync_probe_table() {
            local iface="$1" table="$2" gw="$3" ip="$4" subnet="$5"
            if [ -n "$gw" ] && [ -n "$ip" ]; then
              if [ -n "$subnet" ]; then
                ip -4 route replace "$subnet" dev "$iface" src "$ip" table "$table"
              fi
              ip -4 route replace default via "$gw" dev "$iface" src "$ip" table "$table"
            else
              ip -4 route flush table "$table" 2>/dev/null || true
            fi
          }

          # Probe every target on one WAN and populate probe_metrics lines so
          # Prometheus tracks per-target success and RTT (for jitter graphs).
          probe_if() {
            local iface="$1" role="$2" gw="$3" ip="$4" target out rtt ok=1
            if [ -z "$gw" ] || [ -z "$ip" ]; then
              for target in "''${TARGETS[@]}"; do
                probe_lines+="greennet_wan_probe_success{interface=\"$iface\",role=\"$role\",target=\"$target\"} 0"$'\n'
              done
              return 1
            fi
            for target in "''${TARGETS[@]}"; do
              if out="$(ping -n -c "$PING_COUNT" -i 0.2 -W "$PING_TIMEOUT" -Q "$PROBE_TOS" -I "$iface" "$target" 2>/dev/null)"; then
                ok=0
                rtt="$(awk -F' = ' '/^rtt /{ split($2, a, "/"); printf "%.6f", a[2]/1000; exit }' <<<"$out")"
                if [ -z "$rtt" ]; then
                  rtt="$(awk -F'time=' 'NF>1 { split($2, a, " "); printf "%.6f", a[1]/1000; exit }' <<<"$out")"
                fi
                probe_lines+="greennet_wan_probe_success{interface=\"$iface\",role=\"$role\",target=\"$target\"} 1"$'\n'
                if [ -n "$rtt" ]; then
                  rtt_lines+="greennet_wan_probe_rtt_seconds{interface=\"$iface\",role=\"$role\",target=\"$target\"} $rtt"$'\n'
                fi
              else
                probe_lines+="greennet_wan_probe_success{interface=\"$iface\",role=\"$role\",target=\"$target\"} 0"$'\n'
              fi
            done
            return "$ok"
          }

          write_metrics() {
            local active=0 ipv6_unreach=0 p_dhcp=0 b_dhcp=0 p_up=1 b_up=1 tmp
            [ "$state" = "backup" ] && active=1
            [ "$state" = "backup" ] && ipv6_unreach=1
            [ -n "$p_gw" ] && [ -n "$p_ip" ] && p_dhcp=1
            [ -n "$b_gw" ] && [ -n "$b_ip" ] && b_dhcp=1
            [ "$fail_count" -ge "$FAIL_THRESHOLD" ] && p_up=0
            [ "$backup_fail_count" -ge "$BACKUP_FAIL_THRESHOLD" ] && b_up=0

            tmp="$METRICS_FILE.tmp"
            {
              cat <<EOF
          # HELP greennet_wan_failover_active 1 when routing over backup WAN, 0 when on primary.
          # TYPE greennet_wan_failover_active gauge
          greennet_wan_failover_active $active
          # HELP greennet_wan_ipv6_unreachable_override 1 when IPv6 default route is overridden to unreachable.
          # TYPE greennet_wan_ipv6_unreachable_override gauge
          greennet_wan_ipv6_unreachable_override $ipv6_unreach
          # HELP greennet_wan_up 1 unless the WAN has failed its consecutive probe threshold.
          # TYPE greennet_wan_up gauge
          greennet_wan_up{interface="$PRIMARY_IF",role="primary"} $p_up
          greennet_wan_up{interface="$BACKUP_IF",role="backup"} $b_up
          # HELP greennet_wan_probe_ok 1 when at least one probe target responded on this tick.
          # TYPE greennet_wan_probe_ok gauge
          greennet_wan_probe_ok{interface="$PRIMARY_IF",role="primary"} $p_ok
          greennet_wan_probe_ok{interface="$BACKUP_IF",role="backup"} $b_ok
          # HELP greennet_wan_dhcp_present 1 when both DHCPv4 gateway and address are present on the WAN.
          # TYPE greennet_wan_dhcp_present gauge
          greennet_wan_dhcp_present{interface="$PRIMARY_IF",role="primary"} $p_dhcp
          greennet_wan_dhcp_present{interface="$BACKUP_IF",role="backup"} $b_dhcp
          # HELP greennet_wan_consecutive_failures Consecutive failed probe ticks on each WAN.
          # TYPE greennet_wan_consecutive_failures gauge
          greennet_wan_consecutive_failures{interface="$PRIMARY_IF",role="primary"} $fail_count
          greennet_wan_consecutive_failures{interface="$BACKUP_IF",role="backup"} $backup_fail_count
          # HELP greennet_wan_consecutive_recoveries Consecutive healthy probe ticks on primary WAN while in backup.
          # TYPE greennet_wan_consecutive_recoveries gauge
          greennet_wan_consecutive_recoveries{interface="$PRIMARY_IF",role="primary"} $recover_count
          # HELP greennet_wan_switches_total Total failover and failback transitions.
          # TYPE greennet_wan_switches_total counter
          greennet_wan_switches_total{to="backup"} $switches_to_backup
          greennet_wan_switches_total{to="primary"} $switches_to_primary
          # HELP greennet_wan_last_switch_timestamp_seconds Unix timestamp of last WAN transition (0 if none since start).
          # TYPE greennet_wan_last_switch_timestamp_seconds gauge
          greennet_wan_last_switch_timestamp_seconds $last_switch_ts
          # HELP greennet_wan_probe_success 1 when the individual probe target responded on the WAN.
          # TYPE greennet_wan_probe_success gauge
          EOF
              printf '%s' "$probe_lines"
              if [ -n "$rtt_lines" ]; then
                printf '# HELP greennet_wan_probe_rtt_seconds Ping round-trip time to probe target on the WAN.\n'
                printf '# TYPE greennet_wan_probe_rtt_seconds gauge\n'
                printf '%s' "$rtt_lines"
              fi
            } >"$tmp"
            chmod 644 "$tmp"
            mv "$tmp" "$METRICS_FILE"
          }

          apply_backup() {
            local gw="$1" ip="$2"
            ip -4 route replace default via "$gw" dev "$BACKUP_IF" src "$ip" metric "$OVERRIDE_METRIC"
            ip -6 route replace unreachable default metric "$OVERRIDE_METRIC"
          }

          clear_override() {
            ip -4 route del default metric "$OVERRIDE_METRIC" 2>/dev/null || true
            ip -6 route del unreachable default metric "$OVERRIDE_METRIC" 2>/dev/null || true
          }

          cleanup() {
            trap - EXIT TERM INT
            log "stopping, clearing failover overrides and probe rules"
            clear_override
            ip -4 rule del pref "$RULE_PREF_PRIMARY" 2>/dev/null || true
            ip -4 rule del pref "$RULE_PREF_BACKUP" 2>/dev/null || true
            ip -4 route flush table "$PRIMARY_TABLE" 2>/dev/null || true
            ip -4 route flush table "$BACKUP_TABLE" 2>/dev/null || true
          }
          trap cleanup EXIT TERM INT

          # Clean any stale overrides left by an unclean exit before starting.
          clear_override
          ensure_rule "$RULE_PREF_PRIMARY" "$PRIMARY_IF" "$PRIMARY_TABLE"
          ensure_rule "$RULE_PREF_BACKUP" "$BACKUP_IF" "$BACKUP_TABLE"

          state="primary"
          active_backup=""
          fail_count=0
          backup_fail_count=0
          recover_count=0
          switches_to_backup=0
          switches_to_primary=0
          last_switch_ts=0
          both_down_logged=0
          backup_down_logged=0

          log "started (primary=$PRIMARY_IF backup=$BACKUP_IF targets=''${TARGETS[*]} interval=''${INTERVAL}s)"

          while true; do
            loop_start="$(date +%s)"
            probe_lines=""
            rtt_lines=""
            p_ok=0
            b_ok=0

            p_gw="$(dhcp_gw "$PRIMARY_IF")"
            p_ip="$(iface_ip "$PRIMARY_IF")"
            p_sub="$(iface_subnet "$PRIMARY_IF")"
            b_gw="$(dhcp_gw "$BACKUP_IF")"
            b_ip="$(iface_ip "$BACKUP_IF")"
            b_sub="$(iface_subnet "$BACKUP_IF")"

            sync_probe_table "$PRIMARY_IF" "$PRIMARY_TABLE" "$p_gw" "$p_ip" "$p_sub"
            sync_probe_table "$BACKUP_IF" "$BACKUP_TABLE" "$b_gw" "$b_ip" "$b_sub"

            if probe_if "$PRIMARY_IF" primary "$p_gw" "$p_ip"; then
              p_ok=1
            fi
            if probe_if "$BACKUP_IF" backup "$b_gw" "$b_ip"; then
              b_ok=1
              backup_fail_count=0
            else
              backup_fail_count=$((backup_fail_count + 1))
            fi

            if [ "$p_ok" -eq 1 ]; then
              fail_count=0
              both_down_logged=0
              if [ "$state" = "backup" ]; then
                recover_count=$((recover_count + 1))
                log "primary healthy ($recover_count/$RECOVER_THRESHOLD)"
                if [ "$recover_count" -ge "$RECOVER_THRESHOLD" ]; then
                  clear_override
                  state="primary"
                  active_backup=""
                  recover_count=0
                  backup_down_logged=0
                  switches_to_primary=$((switches_to_primary + 1))
                  last_switch_ts="$(date +%s)"
                  log "switched back to primary ($PRIMARY_IF via $p_gw)"
                fi
              fi
            else
              recover_count=0
              fail_count=$((fail_count + 1))
              if [ "$state" = "primary" ]; then
                if [ "$fail_count" -ge "$FAIL_THRESHOLD" ]; then
                  if [ "$b_ok" -eq 1 ]; then
                    apply_backup "$b_gw" "$b_ip"
                    state="backup"
                    active_backup="$b_gw|$b_ip"
                    both_down_logged=0
                    backup_down_logged=0
                    switches_to_backup=$((switches_to_backup + 1))
                    last_switch_ts="$(date +%s)"
                    log "primary failed ($fail_count checks); switched to backup ($BACKUP_IF via $b_gw src $b_ip, IPv6 set unreachable)"
                  elif [ "$both_down_logged" -eq 0 ] && [ "$backup_fail_count" -ge "$BACKUP_FAIL_THRESHOLD" ]; then
                    log "primary failed ($fail_count checks), backup also unhealthy ($backup_fail_count checks); staying on primary"
                    both_down_logged=1
                  fi
                else
                  log "primary probe failed ($fail_count/$FAIL_THRESHOLD)"
                fi
              else
                # Keep override synced if Andrena's short (600s) lease changes.
                if [ -n "$b_gw" ] && [ -n "$b_ip" ]; then
                  if [ "$active_backup" != "$b_gw|$b_ip" ]; then
                    apply_backup "$b_gw" "$b_ip"
                    active_backup="$b_gw|$b_ip"
                    log "updated backup override ($BACKUP_IF via $b_gw src $b_ip)"
                  fi
                fi
                if [ "$b_ok" -eq 1 ]; then
                  if [ "$backup_down_logged" -eq 1 ]; then
                    log "backup ($BACKUP_IF) healthy again"
                    backup_down_logged=0
                  fi
                elif [ "$backup_fail_count" -ge "$BACKUP_FAIL_THRESHOLD" ] && [ "$backup_down_logged" -eq 0 ]; then
                  log "warning: backup ($BACKUP_IF) probe failed $backup_fail_count consecutive ticks while in failover"
                  backup_down_logged=1
                fi
              fi
            fi

            write_metrics

            elapsed=$(($(date +%s) - loop_start))
            sleep_for=$((INTERVAL - elapsed))
            if [ "$sleep_for" -lt 1 ]; then
              sleep_for=1
            fi
            sleep "$sleep_for"
          done
        '';
      };
    in
    {
      boot.kernelModules = [
        "ifb"
        "sch_cake"
        "sch_ingress"
        "cls_matchall"
        "act_mirred"
      ];

      systemd.services.wan-backup-qos = {
        description = "CAKE egress and IFB ingress shaping on backup WAN (${backupIf}: ${backupDown}/${backupUp})";
        wantedBy = [ "multi-user.target" ];
        after = [ "systemd-networkd.service" ];
        wants = [ "systemd-networkd.service" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
          ExecStart = "${qosScript}/bin/wan-backup-qos start";
          ExecStop = "${qosScript}/bin/wan-backup-qos stop";
        };
      };

      systemd.services.wan-failover = {
        description = "Active dual-WAN failover (${primaryIf} -> ${backupIf})";
        wantedBy = [ "multi-user.target" ];
        after = [ "systemd-networkd.service" ];
        wants = [ "systemd-networkd.service" ];
        serviceConfig = {
          Type = "simple";
          ExecStart = "${failoverScript}/bin/wan-failover";
          Restart = "always";
          RestartSec = "5s";
          RuntimeDirectory = "wan-failover";
          RuntimeDirectoryMode = "0755";

          NoNewPrivileges = true;
          PrivateTmp = true;
          ProtectSystem = "strict";
          ProtectHome = true;
          ProtectKernelModules = true;
          ProtectControlGroups = true;
          RestrictAddressFamilies = [
            "AF_INET"
            "AF_INET6"
            "AF_NETLINK"
            "AF_UNIX"
          ];
          RestrictNamespaces = true;
          LockPersonality = true;
          CapabilityBoundingSet = [
            "CAP_NET_ADMIN"
            "CAP_NET_RAW"
          ];
          AmbientCapabilities = [
            "CAP_NET_ADMIN"
            "CAP_NET_RAW"
          ];
        };
      };
    };
}
