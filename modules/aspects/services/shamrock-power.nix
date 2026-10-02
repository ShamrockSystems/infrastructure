# shamrock-power: greennet's end of the UPS-monitoring overlay.
#
# The network itself, and why it is a WireGuard overlay rather than a VLAN, is
# described in ipam/default.nix. The nodes' end is modules/aspects/nut-node.nix.
# Who may reach it is router/firewall.nix: Home Assistant to tcp/3493, and the
# home network for administration.
#
# Peers come straight from IPAM, so a new NUT node is one entry there -- this
# file does not change.
{ den, ... }:
let
  ipam = import ../../../ipam;

  power = ipam.networks.shamrock-power;

  # A peer lands in IPAM before its node has a key; it joins once it has one.
  keyedPeers = builtins.filter (p: p.publicKey != null) power.peers;

  prefixLen = builtins.elemAt (builtins.split "/" power.ipv4) 2;
in
{
  den.aspects.shamrock-power = {
    # A only, as the network is. HA is pointed at these names rather than at
    # addresses.
    dns.records = builtins.listToAttrs (
      map (p: {
        name = "${p.hostname}.lan.shamrock.systems";
        value.a = [ p.ipAddress ];
      }) power.peers
    );

    nixos =
      { config, pkgs, ... }:
      {
        # Plain networkd units, for the reason given in slzb-mr3u.nix: a key
        # that fails to decrypt must take down this tunnel, not networkd and
        # with it the whole router.
        sops.secrets."wireguard/shamrock-power/private-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          owner = "systemd-network";
          mode = "0400";
          restartUnits = [ "systemd-networkd.service" ];
        };

        environment.systemPackages = [ pkgs.wireguard-tools ];

        systemd.network.netdevs."40-${power.interface}" = {
          netdevConfig = {
            Name = power.interface;
            Kind = "wireguard";
          };
          wireguardConfig = {
            ListenPort = power.listenPort;
            PrivateKeyFile = config.sops.secrets."wireguard/shamrock-power/private-key".path;
            RouteTable = "main";
          };
          # /32 per node: a node may only ever speak as itself, so one
          # compromised Pi cannot impersonate another's UPS.
          wireguardPeers = map (p: {
            PublicKey = p.publicKey;
            AllowedIPs = [ "${p.ipAddress}/32" ];
          }) keyedPeers;
        };
        systemd.network.networks."40-${power.interface}" = {
          matchConfig.Name = power.interface;
          address = [ "${power.gateway}/${prefixLen}" ];
        };
      };
  };
}
