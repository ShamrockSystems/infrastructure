# Serves the Arista's startup-config for Zero Touch Provisioning.
#
# The switch boots with empty flash, DHCPs on every port, gets option 67
# (boot-file-name) from Kea pointing here, downloads this file over HTTP,
# writes it to flash and reboots into it.
#
# EOS sends identifying headers with the GET -- X-Arista-SystemMAC,
# X-Arista-Serial, X-Arista-SKU, X-Arista-HardwareVersion -- so the access log
# is evidence that the *switch* fetched the config, rather than us assuming a
# 200 in the log was the right client.
{ ipam, keys, ... }:
{
  den.aspects.router-ztp.nixos =
    { pkgs, lib, ... }:
    let
      oob = ipam.networks.shamrock-oob;

      startupConfig = pkgs.writeText "arista-startup-config" (
        import ../../network/arista/_startup-config.nix { inherit lib ipam keys; }
      );
    in
    {
      # nginx binds to a specific address, which does not exist until networkd
      # has configured the out-of-band link. Without this the unit loses a
      # start race and only recovers on its restart timer -- fine most of the
      # time, but the ZTP window is exactly when it must already be listening.
      boot.kernel.sysctl."net.ipv4.ip_nonlocal_bind" = 1;

      systemd.services.nginx = {
        after = [ "systemd-networkd.service" ];
        wants = [ "systemd-networkd.service" ];
      };

      services.nginx = {
        enable = true;
        # Bound to the out-of-band link only. It never listens on WAN, home or
        # the management VLAN; the config is unauthenticated, so reachability
        # is the access control.
        virtualHosts.ztp = {
          listen = [
            {
              addr = oob.gateway;
              port = 80;
            }
          ];
          locations."= /ztp/startup-config".alias = startupConfig;
          extraConfig = "access_log /var/log/nginx/ztp.log ztp;";
        };
        commonHttpConfig = ''
          log_format ztp '$time_iso8601 $remote_addr "$request" $status $body_bytes_sent '
                         'mac=$http_x_arista_systemmac serial=$http_x_arista_serial '
                         'sku=$http_x_arista_sku hw=$http_x_arista_hardwareversion '
                         'arch=$http_x_arista_architecture';
        '';
      };
    };
}
