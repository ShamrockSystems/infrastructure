# Least-privilege SSH access for autonomous coding agents inside `herdr`.
#
# Three layered pieces, all keyed off `keys/default.nix` and `ipam/default.nix`:
#
#   1. `agent-ro` (opt-in per host: greennet, dandelion0, nut-*):
#      A normal user with POSIX bash (not nushell, which trips up coding agents
#      expecting POSIX sh), NOT in `wheel`, in `systemd-journal`, authorized for
#      `keys.herdrAgent`. Privileged read-only inspection goes through an
#      immutable Nix-store `agent-diag` wrapper with strict subcommands --
#      never sudoers glob rules -- so prompt injection cannot pivot to root or
#      read `/run/secrets/*`.
#
#   2. Tier 2 SSH User CA (bundled into `agent-ro` hosts):
#      Scoped strictly inside `Match User shamrock`: `TrustedUserCAKeys` trusts
#      `keys.agentCa` (private key stays on the operator workstation) and
#      `keys.agentCaOpenbao` (OpenBao's, signing what the operator approves
#      at grants.shamrock.systems: ../kubernetes/apps/grants.nix), and
#      `AuthorizedPrincipalsFile` accepts ONLY `agent-ops-<hostname>`.
#      - Certificates can never log in as `root`, `agent-ro`, or `agent-jump`.
#      - A short-lived cert minted for `dandelion0` (`just agent-grant`) is
#        rejected on `greennet` and every other host.
#      - Ordinary `keys.shamrock` public-key auth is unaffected.
#
#   3. `agent-jump` (greennet only):
#      Restricted SSH ProxyJump bastion for `herdr` over `wg-herdr`. Locked to
#      `from="172.27.67.2",restrict,port-forwarding` in authorized_keys AND a
#      `Match User agent-jump` block with `ForceCommand nologin`, `PermitTTY no`,
#      and an IPAM-generated `PermitOpen` list of exact `<ip>:22` targets, plus
#      the Kubernetes API endpoints (`<ip>:6443` per node, the API ClusterIP
#      on 443).
#      Zero L3 forwarding off `wg-herdr`, full audit trail in greennet's sshd
#      journal, and aligned with the planned greennet-jump network tightening.
{ ipam, keys, ... }:
let

  wg = ipam.agentOverlay;
  herdrWgIp = wg.peers.herdr.ipAddress;

  # Exact host:port targets `agent-jump` on greennet is allowed to forward to.
  # greennet itself is reached directly over wg-herdr at 172.27.67.1:22.
  internetHosts = ipam.networks.shamrock-internet.statics;
  nutNodes = ipam.networks.shamrock-power.peers ++ ipam.networks.shamrock-power.members;
  # Plus each Kubernetes cluster's API, for the admin kubeconfig herdr holds
  # (services/herdr/): the `kubernetes` Service's ClusterIP, which the
  # cluster announces over BGP once Cilium is up, and each node's own API
  # server on its service-network address, for before that and for when it
  # is not.
  clusters = builtins.attrValues ipam.kubernetes.clusters;
  apiTargets = builtins.concatMap (
    c:
    [ "${c.api.clusterIp}:443" ]
    ++ map (
      n: "${(ipam.staticByName ipam.networks.${c.networks.service} n).ipAddress}:${toString c.api.port}"
    ) c.nodes
  ) clusters;
  permitOpenTargets = map (h: "${h.ipAddress}:22") (internetHosts ++ nutNodes) ++ apiTargets;
in
{
  den.aspects.agent-ro.includes = [
    (
      { host, ... }:
      {
        nixos =
          {
            pkgs,
            lib,
            ...
          }:
          let
            hostName = host.hostName;
            isGreennet = hostName == "greennet";
            isDandelion0 = hostName == "dandelion0";
            isHellebore = lib.hasPrefix "hellebore" hostName;
            isNut = lib.hasPrefix "nut-" hostName;
            isNixbot = hostName == "nixbot";

            # nixbot (../hosts/nixbot/) keeps its logs under its 0700 state
            # directory, which agent-ro can't read, and its web socket
            # without a login shows nothing of a private repository. These
            # print the newest ones, read-only, newest last. Effect logs are
            # stored after nixbot redacts the secrets it injected (effects
            # secrets, git and task tokens; redact.py), the same text the
            # web UI serves; an effect that prints a secret it derived
            # itself would show here too, so effects never do.
            nixbotLogs = "/var/lib/nixbot/logs";

            # Immutable read-only diagnostic wrapper invoked via NOPASSWD sudo.
            # Subcommands are fixed cases with zero user-supplied flags or eval.
            agentDiag = pkgs.writeShellApplication {
              name = "agent-diag";
              runtimeInputs =
                with pkgs;
                [
                  coreutils
                  iproute2
                  systemd
                ]
                ++ lib.optionals isGreennet [
                  nftables
                  frr
                  wireguard-tools
                ]
                ++ lib.optionals isDandelion0 [
                  nftables
                  smartmontools
                  util-linux
                ]
                ++ lib.optionals isHellebore [
                  util-linux
                ]
                ++ lib.optionals isNut [
                  nut
                  usbutils
                ]
                ++ lib.optionals isNixbot [
                  findutils
                  zstd
                ];
              text = ''
                case "''${1:-help}" in
                  network)
                    ip -br addr
                    echo "--- ipv4 routes ---"
                    ip route
                    echo "--- ipv6 routes ---"
                    ip -6 route
                    ;;
                  sockets)
                    ss -tulpn
                    ;;
                  failed)
                    systemctl list-units --failed --no-pager
                    ;;
                  ${lib.optionalString isGreennet ''
                    nft)
                      nft list ruleset
                      ;;
                    bgp)
                      vtysh -c 'show bgp summary' -c 'show ip route bgp' -c 'show ipv6 route bgp'
                      ;;
                    wg)
                      # `wg show` prints public keys, endpoints, and handshakes -- never private keys.
                      wg show
                      ;;
                    leases)
                      cat /var/lib/kea/dhcp4.leases
                      ;;
                    incus)
                      /run/current-system/sw/bin/incus list
                      ;;
                  ''}
                  ${lib.optionalString isDandelion0 ''
                    nft)
                      nft list ruleset
                      ;;
                    smart)
                      smartctl -a /dev/disk/by-id/ata-ST2000DM008-2FR102_ZFL46XJP || true
                      ;;
                    gpus)
                      /run/current-system/sw/bin/nvidia-smi
                      ;;
                    disks)
                      lsblk -o NAME,SIZE,MODEL,FSTYPE,MOUNTPOINT
                      ;;
                  ''}
                  ${lib.optionalString isHellebore ''
                    disks)
                      lsblk -o NAME,SIZE,MODEL,FSTYPE,MOUNTPOINT
                      ;;
                  ''}
                  ${lib.optionalString isNut ''
                    ups)
                      for u in $(upsc -l 2>/dev/null); do
                        echo "=== $u ==="
                        upsc "$u@localhost"
                      done
                      ;;
                    usb)
                      lsusb
                      ;;
                  ''}
                  ${lib.optionalString isNixbot ''
                    effects)
                      # `effects <run>`: that run's whole log (the last
                      # 2000 lines). The number is all that reaches a path,
                      # and only digits pass.
                      if [ -n "''${2:-}" ]; then
                        [[ "$2" =~ ^[0-9]+$ ]] || { echo "agent-diag: effects <run number>" >&2; exit 2; }
                        f=${nixbotLogs}/effects/$2.zst
                        [ -e "$f" ] || { echo "no log for effect run $2"; exit 1; }
                        echo "=== effect run $2 ($(date -r "$f" -Is)) ==="
                        if [ -s "$f" ]; then
                          zstdcat -q "$f" | tail -n 2000 || echo "(unreadable)"
                        else
                          echo "(empty)"
                        fi
                        exit 0
                      fi
                      # The three newest effect runs, last 150 lines each.
                      find ${nixbotLogs}/effects -maxdepth 1 -name '*.zst' -printf '%T@ %p\n' 2>/dev/null \
                        | sort -n | tail -n 3 | while read -r _ f; do
                          echo "=== effect run $(basename "$f" .zst) ($(date -r "$f" -Is)) ==="
                          # An empty log (an effect check with no output)
                          # makes zstdcat fail, which under pipefail ended
                          # the loop before the newest run (2026-12-07).
                          if [ -s "$f" ]; then
                            zstdcat -q "$f" | tail -n 150 || echo "(unreadable)"
                          else
                            echo "(empty)"
                          fi
                        done
                      ;;
                    logs)
                      # Every log file nixbot keeps, newest last: where
                      # they are, how big, when written. `effects` reads
                      # only logs/effects/, and push effects' logs were not
                      # there (2026-12-07); this shows where they went.
                      find ${nixbotLogs} -type f -printf '%TY-%Tm-%Td %TH:%TM  %10s  %P\n' 2>/dev/null \
                        | sort | tail -n 60
                      echo "--- $(find ${nixbotLogs} -type f 2>/dev/null | wc -l) files, $(du -sh ${nixbotLogs} 2>/dev/null | cut -f1) ---"
                      ;;
                    builds)
                      # The newest build's attribute logs, or `builds <n>`'s,
                      # the last 100 lines of each.
                      if [ -n "''${2:-}" ]; then
                        [[ "$2" =~ ^[0-9]+$ ]] || { echo "agent-diag: builds <build number>" >&2; exit 2; }
                        d=${nixbotLogs}/$2
                        [ -d "$d" ] || { echo "no logs for build $2"; exit 1; }
                      else
                        d="$(find ${nixbotLogs} -mindepth 1 -maxdepth 1 -type d -regex '.*/[0-9]+' -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -n 1 | cut -d' ' -f2-)"
                        [ -n "$d" ] || { echo "no build logs"; exit 0; }
                      fi
                      echo "=== build $(basename "$d") ==="
                      for f in "$d"/*.zst; do
                        [ -e "$f" ] || continue
                        echo "--- $(basename "$f" .zst) ---"
                        if [ -s "$f" ]; then
                          zstdcat -q "$f" | tail -n 100 || echo "(unreadable)"
                        else
                          echo "(empty)"
                        fi
                      done
                      ;;
                  ''}
                  help|-h|--help)
                    echo "usage: sudo agent-diag <subcommand>"
                    echo "common:  network | sockets | failed"
                    ${lib.optionalString isGreennet ''echo "greennet: nft | bgp | wg | leases | incus"''}
                    ${lib.optionalString isDandelion0 ''echo "dandelion0: nft | smart | gpus | disks"''}
                    ${lib.optionalString isHellebore ''echo "hellebore: disks"''}
                    ${lib.optionalString isNut ''echo "nut: ups | usb"''}
                    ${lib.optionalString isNixbot ''echo "nixbot: effects [run] | builds [build] | logs"''}
                    ;;
                  *)
                    echo "agent-diag: unknown subcommand '$1' (try 'help')" >&2
                    exit 2
                    ;;
                esac
              '';
            };
          in
          {
            users.users.agent-ro = {
              isNormalUser = true;
              description = "Read-only diagnostic user for coding agents";
              shell = pkgs.bashInteractive;
              extraGroups = [ "systemd-journal" ];
              openssh.authorizedKeys.keys = [
                (
                  if isGreennet then
                    ''from="${herdrWgIp}",no-port-forwarding,no-agent-forwarding,no-X11-forwarding ${keys.herdrAgent}''
                  else
                    "no-port-forwarding,no-agent-forwarding,no-X11-forwarding ${keys.herdrAgent}"
                )
              ];
            };

            environment.systemPackages = [ agentDiag ];

            security.sudo.extraRules = [
              {
                users = [ "agent-ro" ];
                commands = [
                  {
                    command = "/run/current-system/sw/bin/agent-diag";
                    options = [ "NOPASSWD" ];
                  }
                ];
              }
            ];

            # Tier 2 SSH User CA: scoped strictly to `shamrock` and a single
            # per-host principal so a short-lived grant cannot cross hosts or
            # authenticate as `root` / `agent-ro` / `agent-jump`.
            #
            # `mode = "0644"` makes setup-etc copy these as real root-owned
            # files under /etc/ssh instead of symlinking into /nix/store
            # (/nix/store is 1775 root:nixbld, which OpenSSH StrictModes
            # rejects for AuthorizedPrincipalsFile).
            # hawthorn's CA (`just agent-grant`, break-glass) and, once its
            # key is in keys/, OpenBao's (grants.shamrock.systems,
            # ../kubernetes/apps/grants.nix).
            environment.etc."ssh/agent-ca.pub" = {
              text = lib.concatMapStrings (k: "${k}\n") (
                [ keys.agentCa ] ++ lib.optional (keys.agentCaOpenbao != null) keys.agentCaOpenbao
              );
              mode = "0644";
            };
            environment.etc."ssh/authorized_principals.d/shamrock" = {
              text = "agent-ops-${hostName}\n";
              mode = "0644";
            };

            services.openssh.extraConfig = lib.mkAfter ''
              Match User shamrock
                TrustedUserCAKeys /etc/ssh/agent-ca.pub
                AuthorizedPrincipalsFile /etc/ssh/authorized_principals.d/shamrock
            '';
          };
      }
    )
  ];

  den.aspects.agent-jump.nixos =
    { pkgs, lib, ... }:
    {
      users.groups.agent-jump = { };
      users.users.agent-jump = {
        isSystemUser = true;
        group = "agent-jump";
        description = "Restricted SSH ProxyJump bastion for coding agents";
        # Real shell so sshd allows `-W` / ProxyJump; interactive sessions are
        # unconditionally killed by `ForceCommand` + `PermitTTY no` below.
        shell = pkgs.bashInteractive;
        openssh.authorizedKeys.keys = [
          ''from="${herdrWgIp}",restrict,port-forwarding ${keys.herdrAgent}''
        ];
      };

      services.openssh.extraConfig = lib.mkAfter ''
        Match User agent-jump
          AllowTcpForwarding local
          PermitTTY no
          X11Forwarding no
          AllowAgentForwarding no
          ForceCommand ${pkgs.shadow}/bin/nologin
          PermitOpen ${builtins.concatStringsSep " " permitOpenTargets}
      '';
    };
}
