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
# shamrock-switch <test|switch|boot|dry-activate> <toplevel>, as root, refuses
# anything but:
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
# The key: keys.nixbotDeploy, its private half `deploy-ssh-key` in
# secrets/hosts/nixbot.yaml. Null means no deploy user anywhere, so the
# aspect is inert until the operator generates it. Taken only from the
# cluster's pod and node networks, as nix-builder does (nixbot's VM is a pod,
# masqueraded or not), and from the nodes' addresses on the service network,
# which is what a host there (dandelion0) sees after masquerading. Except on the cloud VMs (`restrictFrom = false`, set
# by ./cloud-vm.nix): they see CI as the home's public address after
# greennet's NAT, which is dynamic and not in the repo, so there the key
# alone decides.
#
# What a stolen deploy key gives: re-activating a system for this host that
# attic already holds (including an older one), nothing else. No shell, no
# forwarding, no trusted Nix access.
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

      from = lib.concatStringsSep "," (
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
      keyOptions =
        "restrict"
        + lib.optionalString config.shamrock.deployTarget.restrictFrom '',from="${from}"''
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
          usage() { echo "usage: shamrock-switch <test|switch|boot|dry-activate> <toplevel>" >&2; exit 2; }
          [ "$#" = 2 ] || usage
          action="$1"; path="$2"
          case "$action" in
            test|switch|boot|dry-activate) ;;
            *) usage ;;
          esac
          if ! [[ "$path" =~ ^/nix/store/[0-9a-df-np-sv-z]{32}-nixos-system-${hostName}-[A-Za-z0-9._+-]+$ ]]; then
            echo "shamrock-switch: not a system for ${hostName}: $path" >&2
            exit 1
          fi

          exec 9>/run/shamrock-switch.lock
          flock -n 9 || { echo "shamrock-switch: another switch is running" >&2; exit 1; }

          current="$(readlink -f /run/current-system)"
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

          if [ "$action" = switch ] || [ "$action" = boot ]; then
            nix-env --profile /nix/var/nix/profiles/system --set "$path"
          fi
          # nixos-rebuild's way: a transient unit, so the activation survives
          # sshd (and this session) being restarted by it.
          systemd-run -E LOCALE_ARCHIVE -E NIXOS_INSTALL_BOOTLOADER \
            --collect --no-ask-password --pipe --quiet --service-type=exec \
            --unit=shamrock-switch-to-configuration --wait \
            "$path/bin/switch-to-configuration" "$action"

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
          "test /nix/store/"* | "switch /nix/store/"* | "boot /nix/store/"* | "dry-activate /nix/store/"*)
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
      options.shamrock.deployTarget.restrictFrom = lib.mkOption {
        type = lib.types.bool;
        default = true;
        description = "Accept the deploy key only from the cluster's pod and node networks.";
      };

      config = lib.mkIf (keys.nixbotDeploy != null) {
        users.users.deploy = {
          isSystemUser = true;
          group = "deploy";
          # sshd runs the forced command through the login shell.
          useDefaultShell = true;
          openssh.authorizedKeys.keys = [
            "${keyOptions} ${keys.nixbotDeploy}"
          ];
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
