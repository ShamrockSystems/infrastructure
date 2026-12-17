# monitoring-router -- greennet's own router services, exported on loopback
# and scraped by the host's vmagent (../monitoring-agent.nix).
#
# Nothing here opens a port: every exporter listens on 127.0.0.1, greennet's
# input chain and networkd stay untouched, and kernel/userspace reads stay
# local (Kea's control socket, bind's statistics channel, chrony's Unix
# socket, FRR's Unix sockets, WireGuard's netlink dump).
#
# Kea only listens on its control socket once dhcp4.settings asks for it; the
# socket lives in /run/kea, the same RuntimeDirectory Kea owns. bind's
# statistics-channels block is local-only (127.0.0.1:8053, allow localhost)
# and is merged with the RPZ/options in router/dns.nix. FRR runs only bgpd
# (router/bgp.nix), so the exporter's bgp6 collector is on and bfd/ospf are
# off; collecting missing daemons would only record failed collectors.
#
# The greennet tunnel's cloudflared --metrics listener is registered beside
# the service that runs it (services/greennet-tunnel.nix).
#
# nftables named counters are deliberately not exported: nixpkgs has no
# nftables exporter and the router has no named counters today (optional in
# INFRA-11).
{ den, ... }:
{
  den.aspects.monitoring-router.nixos = {
    # Kea's control socket, so kea_exporter can read its counters over Unix.
    services.kea.dhcp4.settings.control-socket = {
      socket-type = "unix";
      socket-name = "/run/kea/dhcp4.sock";
    };

    # bind's XML statistics endpoint on loopback only.
    services.bind.extraConfig = ''
      statistics-channels {
        inet 127.0.0.1 port 8053 allow { localhost; };
      };
    '';

    services.prometheus.exporters = {
      kea = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
        # Run as Kea's own static user/group so the control socket's 0700
        # permissions can be satisfied without opening /run/kea.
        user = "kea";
        group = "kea";
        targets = [ "/run/kea/dhcp4.sock" ];
      };
      bind = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
        bindURI = "http://127.0.0.1:8053/";
      };
      chrony = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
      };
      frr = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
        enabledCollectors = [ "bgp6" ];
        disabledCollectors = [
          "bfd"
          "ospf"
        ];
      };
      wireguard = {
        enable = true;
        listenAddress = "127.0.0.1";
        openFirewall = false;
      };
    };

    shamrock.monitoring.scrapes = {
      kea.port = 9547;
      bind.port = 9119;
      chrony.port = 9123;
      frr.port = 9342;
      wireguard.port = 9586;
    };
  };
}
