# greennet as the estate's NTP server.
#
# Everything downstream needs time and most of it must not reach the internet:
# the Arista runs an EOL image and is deliberately kept offline, and the
# cluster/storage networks have no egress at all. Kubernetes in particular
# fails in confusing ways when node clocks drift.
#
# chrony rather than systemd-timesyncd because timesyncd is a client only --
# it cannot serve. chrony syncs upstream over the WAN and serves inward.
{
  den.aspects.router-ntp.nixos =
    { lib, ... }:
    let
      ipam = import ../../../ipam;

      # Serve every internal network, v4 and ULA. Generated from IPAM so a new
      # network is automatically allowed rather than silently unable to sync.
      served =
        map (n: n.ipv4) (builtins.attrValues ipam.networks)
        ++ map (n: n.ula) (builtins.attrValues ipam.networks)
        ++ [
          ipam.transit.ipv4
          ipam.transit.ula
        ];
    in
    {
      # timesyncd and chrony both want to own the clock.
      services.timesyncd.enable = lib.mkForce false;

      services.chrony = {
        enable = true;
        # Upstream. greennet is the only thing here with internet access.
        servers = [
          "0.nixos.pool.ntp.org"
          "1.nixos.pool.ntp.org"
          "2.nixos.pool.ntp.org"
          "3.nixos.pool.ntp.org"
        ];
        extraConfig = ''
          # Serve the internal networks.
          ${lib.concatMapStringsSep "\n" (net: "allow ${net}") served}

          # Answer even before we have synced upstream ourselves. Without this
          # a cold boot with a slow WAN leaves every downstream device with no
          # time source at all, which is worse than a slightly unsure one.
          local stratum 10

          # Do not accept time *from* clients.
          port 123
        '';
      };
    };
}
