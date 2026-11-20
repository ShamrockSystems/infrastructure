# greennet's end of the WireGuard overlay for coding-agent MicroVMs (`wg-herdr`).
#
# Mirrors modules/aspects/services/slzb-mr3u.nix: declared as plain
# systemd-networkd units rather than networking.wireguard so a secret that
# fails to decrypt takes down only `wg-herdr` and never prevents
# systemd-networkd from bringing up WAN or the LAN interfaces.
#
# All internal agent traffic from `herdr` on dandelion0 rides this tunnel and
# terminates on greennet itself (SSH `agent-ro` / `agent-jump`, and the NanoKVM
# MCP proxy). `IPv4Forwarding = false` here backs up router/firewall.nix's
# explicit forward drops so packets from `wg-herdr` can never be routed onto
# shamrock-mgmt, oob, power, swmgmt, transit, or home even if the firewall
# ruleset failed to load.
{ ... }:
let
  ipam = import ../../../ipam;
  wg = ipam.agentOverlay;
  prefixLen = builtins.elemAt (builtins.split "/" wg.ipv4) 2;
  peers = builtins.attrValues wg.peers;
in
{
  den.aspects.wg-herdr.nixos =
    { config, pkgs, ... }:
    {
      sops.secrets."wireguard/herdr/private-key" = {
        sopsFile = ../../../secrets/hosts/greennet.yaml;
        owner = "systemd-network";
        mode = "0400";
        restartUnits = [ "systemd-networkd.service" ];
      };
      sops.secrets."wireguard/herdr/preshared-key" = {
        sopsFile = ../../../secrets/hosts/greennet.yaml;
        owner = "systemd-network";
        mode = "0400";
        restartUnits = [ "systemd-networkd.service" ];
      };

      environment.systemPackages = [ pkgs.wireguard-tools ];

      systemd.network.netdevs."40-${wg.interface}" = {
        netdevConfig = {
          Name = wg.interface;
          Kind = "wireguard";
        };
        wireguardConfig = {
          ListenPort = wg.listenPort;
          PrivateKeyFile = config.sops.secrets."wireguard/herdr/private-key".path;
          RouteTable = "main";
        };
        wireguardPeers = map (p: {
          PublicKey = p.publicKey;
          PresharedKeyFile = config.sops.secrets."wireguard/herdr/preshared-key".path;
          AllowedIPs = [ "${p.ipAddress}/32" ];
        }) peers;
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
}
