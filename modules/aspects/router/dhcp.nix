# DHCPv4 for the home network, served by Kea.
#
# Kea rather than dnsmasq or networkd's built-in server: it is the maintained
# ISC implementation, it is genuinely declarative (its config is JSON, which Nix
# generates directly), and it handles reservations and multiple subnets without
# growing a second config language.
#
# Two scopes: `home`, and the out-of-band management network -- the latter
# carries DHCP option 67 so the Arista can Zero-Touch Provision from it. The
# remaining shamrock networks sit behind the switch and are not served here.
{
  den.aspects.router-dhcp.nixos =
    { lib, pkgs, ... }:
    let
      ipam = import ../../../ipam;
      home = ipam.networks.home;
      mgmt = ipam.networks.shamrock-mgmt;
      oob = ipam.networks.shamrock-oob;
      arista = ipam.switches.arista;

      mkSubnet = n: extraOptions: {
        id = n.vlan;
        subnet = n.ipv4;
        interface = n.interface;
        pools = [ { pool = "${n.dhcp.pool.start} - ${n.dhcp.pool.end}"; } ];
        option-data = [
          {
            name = "routers";
            data = n.gateway;
          }
        ]
        ++ extraOptions;
        reservations = map (r: {
          hw-address = r.hwAddress;
          ip-address = r.ipAddress;
          inherit (r) hostname;
        }) n.dhcp.reservations;
      };
    in
    {
      services.kea.dhcp4 = {
        enable = true;
        settings = {
          interfaces-config = {
            interfaces = [
              home.interface
              mgmt.interface
              oob.interface
            ];
            # Kea cannot open a raw socket on a carrier-less interface, and it
            # will not begin serving *any* scope until this retry loop ends.
            # Keep it short: a long retry window is a DHCP outage on every
            # other interface, which is far worse than a late-arriving link.
            # The udev rule below is what actually handles links coming up.
            service-sockets-max-retries = 5;
            service-sockets-retry-wait-time = 2000;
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
            (mkSubnet home [
              {
                name = "domain-name-servers";
                # greennet itself, since modules/aspects/router/dns.nix. It is
                # authoritative for the lan.* zones and recurses to Cloudflare
                # for everything else.
                data = home.gateway;
              }
              {
                # So `ping ha` finds ha.lan.greencappuccino.net unqualified.
                name = "domain-search";
                data = "lan.greencappuccino.net, lan.shamrock.systems";
              }
            ])

            # Management network: BMCs and the 10/100 kit. No DNS handed out --
            # nothing here should resolve or reach the internet.
            (mkSubnet mgmt [ ])

            # The out-of-band link, and the ZTP scope. Option 67
            # (boot-file-name) is what puts the Arista's startup-config in its
            # hands: it boots with empty flash, DHCPs on every port including
            # Management1, and fetches that URL over this link.
            (mkSubnet oob [
              {
                name = "boot-file-name";
                data = arista.ztpUrl;
              }
            ])
          ];
        };
      };

      # Kea needs its interface up first; without this it can start before
      # networkd has assigned 10.10.0.1 and then fail its socket bind.
      systemd.services.kea-dhcp4-server = {
        after = [ "systemd-networkd-wait-online.service" ];
        wants = [ "systemd-networkd.service" ];
      };

      # Kea opens its DHCP sockets once, at startup, and gives up on any
      # interface that is not running. Three of the four come up late -- the
      # OOB link when the Arista powers on, the management VLAN only once its
      # parent trunk has carrier, and br-home only once its port does, since a
      # bridge has no carrier of its own -- so nudge Kea whenever one changes
      # state.
      #
      # --no-block because udev RUN must not wait on systemd. Restarting Kea
      # does not itself change carrier, so this cannot loop.
      services.udev.extraRules = ''
        SUBSYSTEM=="net", ACTION=="change", KERNEL=="${oob.interface}", RUN+="${pkgs.systemd}/bin/systemctl restart --no-block kea-dhcp4-server.service"
        SUBSYSTEM=="net", ACTION=="change", KERNEL=="${ipam.transit.interface}", RUN+="${pkgs.systemd}/bin/systemctl restart --no-block kea-dhcp4-server.service"
        SUBSYSTEM=="net", ACTION=="change", KERNEL=="${mgmt.interface}", RUN+="${pkgs.systemd}/bin/systemctl restart --no-block kea-dhcp4-server.service"
        SUBSYSTEM=="net", ACTION=="change", KERNEL=="${home.interface}", RUN+="${pkgs.systemd}/bin/systemctl restart --no-block kea-dhcp4-server.service"
      '';
    };
}
