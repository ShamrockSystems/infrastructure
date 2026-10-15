# shamrock-power: greennet's end of the UPS-monitoring network.
#
# The network itself, and why it is both a VLAN and a WireGuard overlay, is
# described in ipam/default.nix. The nodes' end is modules/aspects/nut-node.nix.
# Who may reach it is router/firewall.nix: Home Assistant and the Arista's
# server networks to tcp/3493, and the home network for administration.
#
# Nodes come straight from IPAM, so a new NUT node is one entry there -- this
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
      }) (power.peers ++ power.members)
    );

    nixos =
      { config, pkgs, ... }:
      {
        # --- VLAN 62, tagged on the trunk to the Arista ---------------------
        # Attached to the trunk by router/networkd.nix. Like shamrock-mgmt,
        # the switch only bridges it; the gateway is here, so every packet a
        # rack node sends off its segment meets the forward chain.
        systemd.network.netdevs."30-${power.vlanInterface}" = {
          netdevConfig = {
            Name = power.vlanInterface;
            Kind = "vlan";
          };
          vlanConfig.Id = power.vlan;
        };
        systemd.network.networks."40-${power.vlanInterface}" = {
          matchConfig.Name = power.vlanInterface;
          address = [ "${power.gateway}/${prefixLen}" ];
          networkConfig = {
            LinkLocalAddressing = "no";
            IPv4Forwarding = true;
            ConfigureWithoutCarrier = true;
          };
          linkConfig.RequiredForOnline = "no";
        };

        # --- The WireGuard overlay -------------------------------------------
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
          # compromised Pi cannot impersonate another's UPS. These are also
          # the routes that carry the overlay's share of the /24.
          wireguardPeers = map (p: {
            PublicKey = p.publicKey;
            AllowedIPs = [ "${p.ipAddress}/32" ];
          }) keyedPeers;
        };
        systemd.network.networks."40-${power.interface}" = {
          matchConfig.Name = power.interface;
          # A /32, not the /24: the VLAN owns the subnet's connected route.
          # The per-peer routes above are more specific, so overlay nodes are
          # still reached through here. Same address as on the VLAN, so a node
          # sees the same gateway whichever way it is attached.
          address = [ "${power.gateway}/32" ];
        };
      };
  };
}
