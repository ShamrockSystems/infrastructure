# The SLZB-MR3U coordinator: its name, and the tunnel that fronts its radios.
#
# The device is an SMLIGHT SLZB-MR3U running our own ESPHome firmware rather
# than SLZB-OS. One ESP32-S3 carrying two radios -- a TI CC2674P10 running
# Z-Stack for Zigbee, and a Silabs EFR32MG24 running an OpenThread RCP for
# Thread -- each exposed as a raw TCP socket, plus a Bluetooth proxy. ZHA drives
# the first, the OpenThread Border Router add-on the second. The firmware itself
# is not managed here; it is a hand-loaded config on the ESPHome server, kept in
# reference/slzb-mr3u.yaml.
#
# ## Why there is a VPN to a device on the same LAN
#
# stream_server has no authentication and no encryption. Whatever reaches TCP
# 7638 can form, join or leave the Zigbee network and read its network key --
# there is no credential to get wrong, and nothing to log.
#
# The device sits on br-home because the unmanaged PoE switch it hangs off
# cannot tag VLANs, and ESPHome's W5500 ethernet component cannot tag for
# itself. br-home is a single flat segment and router/networkd.nix deliberately
# sets bridge-nf-call-iptables=0, so frames between two devices on it never
# reach the filter. There is no rule we could write here that would see that
# traffic.
#
# So the point of WireGuard is not confidentiality on the wire. With `bind_wg`
# the stream servers listen *only* on the tunnel address, which means nothing is
# bound on 10.10.2.2 for a neighbour to connect to at all. Reaching the radios
# now requires routing through greennet -- which puts the packets back under the
# forward chain, where router/firewall.nix can say that Home Assistant is the
# only thing allowed to talk to them. The tunnel restores our jurisdiction; the
# firewall is what actually decides.
#
# The server side is here rather than in the Home Assistant WireGuard add-on.
# Inside HAOS, wg0 exists only in the add-on's own container while ZHA and OTBR
# run in others, which forces a set of DNAT rules inside that add-on and a race
# at boot between it and OTBR. greennet is already the router and already holds
# the policy, so none of that applies.
{ den, ... }:
let
  ipam = import ../../../ipam;

  home = ipam.networks.home;
  coordinator = ipam.reservationByName home "slzb-mr3u";

  name = "slzb-mr3u.lan.greencappuccino.net";
in
{
  den.aspects.slzb-mr3u = {
    dns = {
      # A only, deliberately. ESPHome's ethernet component leaves IPv6 off
      # unless asked, and ipam.ulaOf is only valid for hosts that form EUI-64 --
      # see the caveat in ipam/default.nix. Nothing needs to reach this device
      # over v6, so there is no reason to take on an address we cannot derive
      # with confidence. If that changes, enable IPv6 on the device first and
      # read back the address it actually forms rather than assuming.
      records.${name}.a = [ coordinator.ipAddress ];
    };

    # ── WireGuard ─────────────────────────────────────────────────────────
    #
    # 172.27.66.0/24 is deliberately outside the 10.0.0.0/8 IPAM scheme: it is
    # a point-to-point tunnel, not a network anything lives on, and putting it
    # in ipam/default.nix would imply it has a VLAN and a gateway.
    #
    # greennet's private key and the preshared key are in
    # secrets/hosts/greennet.yaml. The device holds the other half of the pair
    # and the same preshared key in its ESPHome secrets.yaml, and carries
    # greennet's public key inline -- a public key is not a secret.
    #
    # Order matters when changing either side: bring greennet up first. The
    # device's stream servers cannot bind until the tunnel exists, and while
    # they are unbound the radios are unreachable. The ESPHome API stays on the
    # LAN address either way, so OTA is always available to back out.
    #
    nixos =
      { config, pkgs, ... }:
      {
        # Declared as plain networkd units rather than networking.wireguard.
        # Under networkd that module hands the keys to systemd-networkd itself
        # as LoadCredential=, so a secret that fails to decrypt -- a host key
        # not yet rekeyed, say -- stops networkd from starting at all, and the
        # router loses every interface it has, WAN included. PrivateKeyFile=
        # and PresharedKeyFile= are read when the netdev is created, so the
        # same failure takes down wg0 and nothing else.
        #
        # networkd reads them as systemd-network, hence the owner. It is still
        # networkd that must restart when they change, and the keys still never
        # land in the world-readable netdev file -- only their paths do.
        sops.secrets."wireguard/slzb-mr3u/private-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          owner = "systemd-network";
          mode = "0400";
          restartUnits = [ "systemd-networkd.service" ];
        };
        sops.secrets."wireguard/slzb-mr3u/preshared-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          owner = "systemd-network";
          mode = "0400";
          restartUnits = [ "systemd-networkd.service" ];
        };

        # networking.wireguard used to bring `wg` along; this does not.
        environment.systemPackages = [ pkgs.wireguard-tools ];

        systemd.network.netdevs."40-wg0" = {
          netdevConfig = {
            Name = "wg0";
            Kind = "wireguard";
          };
          wireguardConfig = {
            ListenPort = 51820;
            # The path, never the value: anything interpolated into a
            # derivation is world-readable in the store. See
            # modules/aspects/sops.nix.
            PrivateKeyFile = config.sops.secrets."wireguard/slzb-mr3u/private-key".path;
            # Install AllowedIPs as routes, as networking.wireguard did.
            RouteTable = "main";
          };
          wireguardPeers = [
            {
              # The device's public key -- not a secret, and it has to match
              # what the ESPHome config generated.
              PublicKey = "yzFaiI7gDlaCnNL5ieaDs+8ouKDy0MTI+X1r8Sdva1I=";
              PresharedKeyFile = config.sops.secrets."wireguard/slzb-mr3u/preshared-key".path;
              AllowedIPs = [ "172.27.66.2/32" ];
            }
          ];
        };
        systemd.network.networks."40-wg0" = {
          matchConfig.Name = "wg0";
          address = [ "172.27.66.1/24" ];
        };
      };
  };
}
