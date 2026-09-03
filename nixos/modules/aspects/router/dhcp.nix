# DHCPv4 for the home network, served by Kea.
#
# Kea rather than dnsmasq or networkd's built-in server: it is the maintained
# ISC implementation, it is genuinely declarative (its config is JSON, which Nix
# generates directly), and it handles reservations and multiple subnets without
# growing a second config language.
#
# Only `home` gets DHCP. The shamrock networks sit behind the Arista and are
# statically addressed or served by the switch.
{
  den.aspects.router-dhcp.nixos =
    { lib, ... }:
    let
      ipam = import ../../../ipam;
      home = ipam.networks.home;
    in
    {
      services.kea.dhcp4 = {
        enable = true;
        settings = {
          interfaces-config = {
            interfaces = [ home.interface ];
            # Do not start before the interface has its address.
            service-sockets-max-retries = 5;
            service-sockets-retry-wait-time = 5000;
          };

          lease-database = {
            type = "memfile";
            persist = true;
            name = "/var/lib/kea/dhcp4.leases";
          };

          valid-lifetime = 3600;
          renew-timer = 900;
          rebind-timer = 1800;

          # Log to journald like everything else.
          loggers = [
            {
              name = "kea-dhcp4";
              severity = "INFO";
              output_options = [ { output = "stdout"; } ];
            }
          ];

          subnet4 = [
            {
              id = home.vlan;
              subnet = home.ipv4;
              interface = home.interface;
              pools = [ { pool = "${home.dhcp.pool.start} - ${home.dhcp.pool.end}"; } ];
              option-data = [
                {
                  name = "routers";
                  data = home.gateway;
                }
                {
                  name = "domain-name-servers";
                  # Public resolvers for now. A local recursive resolver with
                  # split-horizon for internal names is a deliberate follow-up.
                  data = "1.1.1.1, 9.9.9.9";
                }
              ];
              reservations = map (r: {
                hw-address = r.hwAddress;
                ip-address = r.ipAddress;
                inherit (r) hostname;
              }) home.dhcp.reservations;
            }
          ];
        };
      };

      # Kea needs its interface up first; without this it can start before
      # networkd has assigned 10.10.0.1 and then fail its socket bind.
      systemd.services.kea-dhcp4-server = {
        after = [ "systemd-networkd-wait-online.service" ];
        wants = [ "systemd-networkd.service" ];
      };
    };
}
