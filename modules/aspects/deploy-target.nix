# deploy-target: a host CI (nixbot, ../hosts/nixbot/) may deploy to, P5 step
# 2 of the plan. The effect is in ../ci/effects.nix.
#
#   nixbot effect --ssh--> deploy@<host>  (forced command, `restrict`)
#     1. nix-daemon --stdio   as an untrusted Nix user: `nix copy` of the
#                             system's closure from the cluster's attic
#                             cache, the host substituting cache.nixos.org's
#                             paths itself. An untrusted user can only add
#                             paths signed by a key in trusted-public-keys,
#                             so what arrives is cache.nixos.org's or
#                             attic's, never something unsigned.
#     2. <action> <toplevel>  through sudo, `shamrock-switch`, below.
#
# shamrock-switch <test|switch|boot|dry-activate|try|confirm> <toplevel>, or
# `rollback` or `health`, as root. `try` / `confirm` / `rollback` are the safe switch
# (P6 of the plan, used for the hellebores): `try` activates without touching
# the profile or bootloader and arms a 10-minute timer that rolls back;
# `confirm` keeps it (profile, boot default, timer cancelled); `rollback`
# returns to the profile's system now. If CI never comes back, the timer
# rolls back; a reboot would too. `health` runs the host's own health checks
# (shamrock.deployTarget.healthCheck; none means healthy), for CI to call
# between `try` and `confirm` where it can't check from outside (greennet).
# The path checks below apply to every
# action that takes a path; it refuses anything but:
#   - a store path named nixos-system-<this host>-..., so one host's key
#     can't activate another host's system;
#   - signed by the attic cache (keys.nixCache.hellebore), checked on the
#     toplevel in the local store: it can only have that signature if it came
#     from attic, which only nixbot and cluster-admins can push to (the gap
#     the operator accepted on 2026-12-07; see the plan). A system the
#     operator built on the host itself is unsigned and refused, unless it is
#     already the running one, which is a no-op.
# Then it does what nixos-rebuild does: set the system profile (switch,
# boot), and run switch-to-configuration in its own transient unit, so sshd
# restarting under it doesn't kill the activation. One at a time (flock).
# It never reboots: when the kernel, initrd or kernel modules differ from the
# booted system's it says "reboot needed", for CI to report.
#
# Who may log in, on the same terms (`restrict`, the source addresses, the
# forced command):
#   - a certificate from OpenBao's deploy SSH CA (keys.deployCa, see
#     ../ci/deploy-ca.nix) whose principal is this host's own deploy
#     effect (`default.deploy-<host>` on a push, `deploy-<host>` from Run
#     now), so one host's certificate is refused by every other host. An
#     authorized_keys `cert-authority` line, so the CA is trusted for this
#     user only, never globally (TrustedUserCAKeys) next to the agents' CA.
#   - keys.nixbotDeploy, the static key (its private half `deploy-ssh-key`
#     in secrets/hosts/nixbot.yaml), until the move to certificates is
#     done; then it goes.
# Both null means no deploy user anywhere: the aspect is inert. Taken only from the
# cluster's pod and node networks, as nix-builder does (nixbot's VM is a pod,
# masqueraded or not), and from the nodes' addresses on the service network,
# which is what a host there (dandelion0) sees after masquerading. Except on the cloud VMs (`restrictFrom = false`, set
# by ./cloud-vm.nix): they see CI as the home's public address after
# greennet's NAT, which is dynamic and not in the repo, so there the key
# alone decides.
#
# What a stolen deploy key gives: re-activating a system for this host that
# attic already holds (including an older one), nothing else. No shell, no
# forwarding, no trusted Nix access. A stolen certificate: the same, for
# this one host, for at most 10 minutes.
#
# `healthPrincipals`: more certificate principals that may only run
# `health` (greennet's, for the Arista's deploy, which checks BGP from
# there): the forced command is the health check itself, whatever is asked.
{ ipam, keys, ... }:
{
  den.aspects.deploy-target.nixos =
    {
      config,
      lib,
      pkgs,
      ...
    }:
    let
      cluster = ipam.kubernetes.clusters.hellebore;
      nodeNet = ipam.networks.${cluster.networks.node};
      serviceNet = ipam.networks.${cluster.networks.service};
      hostName = config.networking.hostName;
      atticKey = keys.nixCache.hellebore;
      ca = import ../ci/_deploy-ca.nix;
      enabled = keys.nixbotDeploy != null || keys.deployCa != null;
      certLine =
        principals: options:
        ''cert-authority,principals="${lib.concatStringsSep "," principals}",${options} ${keys.deployCa}'';
      healthOptions =
        "restrict"
        + lib.optionalString cfg.restrictFrom '',from="${lib.concatStringsSep "," cfg.from}"''
        + '',command="/run/wrappers/bin/sudo -n /run/current-system/sw/bin/shamrock-switch health"'';

      defaultFrom = (
        [
          cluster.pods.ipv4
          cluster.pods.ipv6
          nodeNet.ipv4
          nodeNet.ula
        ]
        # The nodes' own service-network addresses: a pod's traffic to a host
        # on that network (dandelion0) leaves masqueraded to its node's.
        ++ map (n: (ipam.staticByName serviceNet n).ipAddress) cluster.nodes
      );

      # The host's health checks, as root, for `shamrock-switch health`.
      healthCheck = pkgs.writeShellApplication {
        name = "shamrock-health";
        runtimeInputs = [ pkgs.coreutils ] ++ cfg.healthInputs;
        # Checks are usually functions run through a helper.
        excludeShellChecks = [ "SC2329" ];
        text =
          if cfg.healthCheck == "" then "echo \"no health checks for ${hostName}\"" else cfg.healthCheck;
      };
      cfg = config.shamrock.deployTarget;
      keyOptions =
        "restrict"
        + lib.optionalString cfg.restrictFrom '',from="${lib.concatStringsSep "," cfg.from}"''
        + '',command="${deployCommand}"'';

      shamrockSwitch = pkgs.writeShellApplication {
        name = "shamrock-switch";
        runtimeInputs = with pkgs; [
          coreutils
          util-linux
          systemd
          config.nix.package
        ];
        text = ''
          usage() {
            echo "usage: shamrock-switch <test|switch|boot|dry-activate|try|confirm> <toplevel>" >&2
            echo "       shamrock-switch rollback|health" >&2
            exit 2
          }
          rollbackUnit=shamrock-switch-rollback
          profile=/nix/var/nix/profiles/system

          # nixos-rebuild's way: a transient unit, so the activation survives
          # sshd (and this session) being restarted by it.
          activate() {
            systemd-run -E LOCALE_ARCHIVE -E NIXOS_INSTALL_BOOTLOADER \
              --collect --no-ask-password --pipe --quiet --service-type=exec \
              --unit=shamrock-switch-to-configuration --wait \
              "$1/bin/switch-to-configuration" "$2"
          }
          disarm() { systemctl stop "$rollbackUnit.timer" 2>/dev/null || true; }

          # rollback: back to the system profile's, which a `try` never
          # moved. It needs no signature: the profile is what the host boots
          # anyway. Waits for the lock (a `try` still activating holds it),
          # so the dead-man timer can't be lost to a race.
          # health: the host's checks (no lock: a `try` has finished by
          # the time CI asks, and checks only read).
          if [ "''${1:-}" = health ]; then
            [ "$#" = 1 ] || usage
            exec ${lib.getExe healthCheck}
          fi

          if [ "''${1:-}" = rollback ]; then
            [ "$#" = 1 ] || usage
            exec 9>/run/shamrock-switch.lock
            flock -w 1800 9 || { echo "shamrock-switch: lock busy for 30 min" >&2; exit 1; }
            disarm
            current="$(readlink -f /run/current-system)"
            persisted="$(readlink -f "$profile")"
            if [ "$current" = "$persisted" ]; then
              echo "shamrock-switch: already on the profile's system, nothing to roll back"
              exit 0
            fi
            echo "shamrock-switch: rolling back to $persisted"
            activate "$persisted" test
            exit 0
          fi

          [ "$#" = 2 ] || usage
          action="$1"; path="$2"
          case "$action" in
            test|switch|boot|dry-activate|try|confirm) ;;
            *) usage ;;
          esac
          if ! [[ "$path" =~ ^/nix/store/[0-9a-df-np-sv-z]{32}-nixos-system-${hostName}-[A-Za-z0-9._+-]+$ ]]; then
            echo "shamrock-switch: not a system for ${hostName}: $path" >&2
            exit 1
          fi

          exec 9>/run/shamrock-switch.lock
          flock -n 9 || { echo "shamrock-switch: another switch is running" >&2; exit 1; }

          current="$(readlink -f /run/current-system)"

          # confirm: a `try` passed its health checks. Keep it: cancel the
          # dead-man timer, set the profile, make it the boot default. Only
          # for the system that is running, which `try` already checked.
          if [ "$action" = confirm ]; then
            if [ "$path" != "$current" ]; then
              echo "shamrock-switch: $path is not the running system; nothing to confirm" >&2
              exit 1
            fi
            if ! nix store verify --no-contents --sigs-needed 1 \
                --option trusted-public-keys ${lib.escapeShellArg atticKey} "$path"; then
              echo "shamrock-switch: $path is not signed by the attic cache; refusing" >&2
              exit 1
            fi
            disarm
            nix-env --profile "$profile" --set "$path"
            activate "$path" boot
            echo "shamrock-switch: confirmed $path"
            exit 0
          fi

          if [ "$path" = "$current" ] && [ "$action" != boot ]; then
            echo "shamrock-switch: $path is already active"
            exit 0
          fi

          nix-store --realise "$path" >/dev/null
          if ! nix store verify --no-contents --sigs-needed 1 \
              --option trusted-public-keys ${lib.escapeShellArg atticKey} "$path"; then
            echo "shamrock-switch: $path is not signed by the attic cache; refusing" >&2
            exit 1
          fi
          [ -x "$path/bin/switch-to-configuration" ] || { echo "shamrock-switch: no switch-to-configuration in $path" >&2; exit 1; }

          case "$action" in
            try)
              # Activate without touching the profile or the bootloader, with a
              # dead-man timer that rolls back in 10 minutes unless `confirm`
              # comes first. Armed before activating, so a switch that cuts
              # the connection still reverts. It runs this very wrapper (the
              # running system's), not the new system's, which may be the
              # broken thing. A reboot reverts too: the bootloader is untouched.
              self="$(readlink -f "$0")"
              disarm
              systemctl reset-failed "$rollbackUnit.service" 2>/dev/null || true
              systemd-run --quiet --collect --unit="$rollbackUnit" \
                --on-active=600 --timer-property=AccuracySec=1s \
                "$self" rollback
              echo "shamrock-switch: trying $path; rolls back at $(date -d '+10 min' -Is) unless confirmed"
              activate "$path" test
              ;;
            switch|boot)
              nix-env --profile "$profile" --set "$path"
              activate "$path" "$action"
              ;;
            *)
              activate "$path" "$action"
              ;;
          esac

          booted=/run/booted-system
          for f in kernel initrd kernel-modules; do
            if [ "$(readlink -f "$booted/$f")" != "$(readlink -f "$path/$f")" ]; then
              echo "shamrock-switch: reboot needed ($f changed)"
              break
            fi
          done
        '';
      };

      # sshd's forced command: the two things the deploy key may do.
      deployCommand = pkgs.writeShellScript "shamrock-deploy-command" ''
        set -eu
        cmd="''${SSH_ORIGINAL_COMMAND:-}"
        case "$cmd" in
          "nix-daemon --stdio")
            exec ${config.nix.package}/bin/nix-daemon --stdio
            ;;
          rollback | health)
            exec /run/wrappers/bin/sudo -n /run/current-system/sw/bin/shamrock-switch "$cmd"
            ;;
          "test /nix/store/"* | "switch /nix/store/"* | "boot /nix/store/"* | "dry-activate /nix/store/"* | "try /nix/store/"* | "confirm /nix/store/"*)
            # Two words, no shell: the wrapper validates both.
            set -f
            # shellcheck disable=SC2086
            set -- $cmd
            [ "$#" = 2 ] || { echo "deploy: bad command" >&2; exit 2; }
            exec /run/wrappers/bin/sudo -n /run/current-system/sw/bin/shamrock-switch "$1" "$2"
            ;;
          *)
            echo "deploy: not allowed: $cmd" >&2
            exit 2
            ;;
        esac
      '';
    in
    {
      options.shamrock.deployTarget = {
        restrictFrom = lib.mkOption {
          type = lib.types.bool;
          default = true;
          description = "Accept the deploy key only from the addresses in `from`.";
        };
        from = lib.mkOption {
          type = lib.types.listOf lib.types.str;
          default = defaultFrom;
          description = "Where the deploy key is accepted from (sshd `from=`): by default the cluster's pod and node networks and its nodes' service-network addresses.";
        };
        healthCheck = lib.mkOption {
          type = lib.types.lines;
          default = "";
          description = "Shell (bash, strict mode) run as root by `shamrock-switch health`: exits non-zero when the host is unhealthy, saying why.";
        };
        healthInputs = lib.mkOption {
          type = lib.types.listOf lib.types.package;
          default = [ ];
          description = "Packages on the health check's PATH.";
        };
        healthPrincipals = lib.mkOption {
          type = lib.types.listOf lib.types.str;
          default = [ ];
          description = "Deploy CA certificate principals that may only run `health` here (another host's deploy effect that checks this one).";
        };
      };

      config = lib.mkIf enabled {
        users.users.deploy = {
          isSystemUser = true;
          group = "deploy";
          # sshd runs the forced command through the login shell.
          useDefaultShell = true;
          # Same logind/switch-to-configuration-ng race as nix-builder when a
          # short `nix copy` or `dry-activate` SSH session tears down ~10s later
          # mid-activation.
          linger = true;
          openssh.authorizedKeys.keys =
            lib.optional (keys.deployCa != null) (certLine (ca.hostPrincipals hostName) keyOptions)
            ++ lib.optional (keys.deployCa != null && cfg.healthPrincipals != [ ]) (
              certLine cfg.healthPrincipals healthOptions
            )
            ++ lib.optional (keys.nixbotDeploy != null) "${keyOptions} ${keys.nixbotDeploy}";
        };
        users.groups.deploy = { };

        # What the untrusted deploy user may import, and what shamrock-switch
        # checks the toplevel against.
        nix.settings.extra-trusted-public-keys = [ atticKey ];

        environment.systemPackages = [ shamrockSwitch ];
        security.sudo.extraRules = [
          {
            users = [ "deploy" ];
            commands = [
              {
                command = "/run/current-system/sw/bin/shamrock-switch";
                options = [ "NOPASSWD" ];
              }
            ];
          }
        ];
      };
    };
}
