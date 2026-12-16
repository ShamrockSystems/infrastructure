# CI's WireGuard overlay (`wg-deploy`, ipam.deployOverlay): greennet's end
# (`wg-deploy` aspect) and the restricted `deploy-jump` user (`deploy-jump`
# aspect), both on greennet. nixbot's end is in ../../hosts/nixbot/nixbot.nix.
#
#   nixbot (KubeVirt, masqueraded to its node) --udp 51823--> greennet transit
#     wg-deploy 172.27.68.2 -> 172.27.68.1:22
#       deploy@greennet          (deploy-target, once greennet is one)
#       deploy-jump@greennet -W  <NUT Pi>:22, deploy@<Pi>
#                                <Arista OOB>:22, nixbot@arista (manual deploy-arista)
#
# The wg-herdr pattern (./wg-herdr.nix), as a separate tunnel so greennet's
# firewall and sshd can tell CI from the agents: plain networkd units, so a
# secret that fails to decrypt takes down only this link; IPv4Forwarding off
# on it, backing up router/firewall.nix's forward drops; on greennet only
# ssh from nixbot's overlay address is accepted on it.
#
# Inert until the operator sets both public keys in ipam.deployOverlay and
# puts greennet's private and the preshared key in secrets/hosts/greennet.yaml
# (wireguard/deploy/{private,preshared}-key), nixbot's in nixbot.yaml.
#
# deploy-jump: a ProxyJump bastion like agent-jump (../agent-access.nix),
# with the tunnel: nixbot's deploy key (keys.nixbotDeploy), or a deploy CA
# certificate with the principal `deploy-jump` (keys.deployCa,
# ../../ci/deploy-ca.nix; a `cert-authority` line, so for this user only),
# only from 172.27.68.2, no shell, no tty, local forwards to exactly the NUT Pis' and
# the Arista's out-of-band port 22. What they then accept is their own
# business (a Pi's deploy user; the switch's `nixbot` user, with its own key).
#
# One more line for the TL-SG1024DE's web UI (port 80 on shamrock-swmgmt),
# for CI's deploy-easysmart (../../ci/effects.nix): its certificate carries
# only the effect's own principal (`default.deploy-easysmart`, or
# `deploy-easysmart` from "Run now"), which the deploy CA signs for that
# effect alone, and its line may open the switch's :80 and nothing else.
# Each line carries its own `permitopen`, and sshd allows a forward only
# if both those and the Match block's PermitOpen do, so the `deploy-jump`
# principal every deploy certificate may ask for still reaches only port
# 22 on the Pis and the Arista. The switch's password is the real gate
# (released by an approval in grants); this only keeps the path narrow.
{
  ipam,
  keys,
  secrets,
  ...
}:
let
  wg = ipam.deployOverlay;
  prefixLen = builtins.elemAt (builtins.split "/" wg.ipv4) 2;
  nixbot = wg.peers.nixbot;
  enabled = wg.greennetPublicKey != null && nixbot.publicKey != null;
  ca = import ../../ci/_deploy-ca.nix;
  nutNodes = ipam.networks.shamrock-power.peers ++ ipam.networks.shamrock-power.members;
  sshTargets = map (a: "${a}:22") (map (n: n.ipAddress) nutNodes ++ [ ipam.switches.arista.oobIpv4 ]);
  easysmartTarget = "${ipam.switches.easysmart.mgmtIpv4}:80";
  permitOpen = targets: builtins.concatStringsSep "," (map (t: ''permitopen="${t}"'') targets);
  jumpOptions =
    targets: ''from="${nixbot.ipAddress}",restrict,port-forwarding,${permitOpen targets}'';
in
{
  den.aspects.wg-deploy.nixos =
    {
      config,
      lib,
      pkgs,
      ...
    }:
    lib.mkIf enabled {
      sops.secrets =
        lib.genAttrs [ "wireguard/deploy/private-key" "wireguard/deploy/preshared-key" ]
          (_: {
            sopsFile = secrets + "/hosts/greennet.yaml";
            owner = "systemd-network";
            mode = "0400";
            restartUnits = [ "systemd-networkd.service" ];
          });

      environment.systemPackages = [ pkgs.wireguard-tools ];

      systemd.network.netdevs."40-${wg.interface}" = {
        netdevConfig = {
          Name = wg.interface;
          Kind = "wireguard";
        };
        wireguardConfig = {
          ListenPort = wg.listenPort;
          PrivateKeyFile = config.sops.secrets."wireguard/deploy/private-key".path;
          RouteTable = "main";
        };
        wireguardPeers = [
          {
            PublicKey = nixbot.publicKey;
            PresharedKeyFile = config.sops.secrets."wireguard/deploy/preshared-key".path;
            AllowedIPs = [ "${nixbot.ipAddress}/32" ];
          }
        ];
      };

      systemd.network.networks."40-${wg.interface}" = {
        matchConfig.Name = wg.interface;
        address = [ "${wg.greennet}/${prefixLen}" ];
        networkConfig = {
          LinkLocalAddressing = "no";
          IPv4Forwarding = false;
        };
        linkConfig.RequiredForOnline = "no";
      };
    };

  den.aspects.deploy-jump.nixos =
    { lib, pkgs, ... }:
    lib.mkIf (enabled && (keys.nixbotDeploy != null || keys.deployCa != null)) {
      users.groups.deploy-jump = { };
      users.users.deploy-jump = {
        isSystemUser = true;
        group = "deploy-jump";
        description = "Restricted SSH ProxyJump bastion for CI's deploys";
        # A real shell, so sshd allows -W; ForceCommand below ends any
        # session that isn't a forward.
        shell = pkgs.bashInteractive;
        # A certificate needs the permit-port-forwarding extension too (sshd
        # takes the intersection); the CA's role adds it.
        openssh.authorizedKeys.keys =
          lib.optionals (keys.deployCa != null) [
            ''cert-authority,principals="${ca.jumpPrincipal}",${jumpOptions sshTargets} ${keys.deployCa}''
            ''cert-authority,principals="${builtins.concatStringsSep "," (ca.hostPrincipals "easysmart")}",${
              jumpOptions [ easysmartTarget ]
            } ${keys.deployCa}''
          ]
          ++ lib.optional (keys.nixbotDeploy != null) "${jumpOptions sshTargets} ${keys.nixbotDeploy}";
      };

      services.openssh.extraConfig = lib.mkAfter ''
        Match User deploy-jump
          AllowTcpForwarding local
          PermitTTY no
          X11Forwarding no
          AllowAgentForwarding no
          ForceCommand ${pkgs.shadow}/bin/nologin
          PermitOpen ${lib.concatStringsSep " " (sshTargets ++ [ easysmartTarget ])}
      '';
    };
}
