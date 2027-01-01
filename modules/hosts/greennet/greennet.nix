# greennet -- the bare-metal home network appliance.
#
# Dual purpose: it runs the home network the smart-home devices sit on, and it
# will manage the Fios IPv6 prefix with separate subnets/VNets for shamrock use.
# None of that routing config exists yet; this aspect currently only brings the
# box to parity with the cloud fleet. Routing, VLANs and prefix delegation land
# here later.
{ den, ... }:
{
  den.aspects.greennet = {
    includes = [
      den.aspects.bare-metal
      den.aspects.router-networkd
      den.aspects.router-failover
      den.aspects.router-dhcp
      den.aspects.router-firewall
      den.aspects.router-bgp
      den.aspects.router-ztp
      den.aspects.router-ntp
      den.aspects.router-dns
      den.aspects.incus
      den.aspects.home-assistant-dns
      den.aspects.llm-gateway-dns
      den.aspects.herdr-dns
      den.aspects.openbao-dns
      den.aspects.monitoring-ingest-dns
      den.aspects.monitoring-agent
      den.aspects.monitoring-router
      den.aspects.kubernetes-dns
      den.aspects.rook-ceph-dns
      den.aspects.rook-ceph-public
      den.aspects.cloudflared-tunnel
      den.aspects.canary-public
      den.aspects.keycloak-public
      den.aspects.argocd-public
      den.aspects.nixbot-public
      den.aspects.grants-public
      den.aspects.projects-public
      den.aspects.transit-tracker-public
      den.aspects.grafana-public
      den.aspects.slzb-mr3u
      den.aspects.shamrock-power
      den.aspects.wg-herdr
      den.aspects.agent-ro
      den.aspects.agent-jump
      den.aspects.wg-deploy
      den.aspects.deploy-jump
      den.aspects.greennet-deploy
      den.aspects.nanokvm-mcp-proxy
      den.aspects.greennet-tunnel
    ];

    nixos = {
      imports = [ ./_hardware-configuration.nix ];

      time.timeZone = "America/New_York";

      i18n.defaultLocale = "en_US.UTF-8";
      i18n.extraLocaleSettings = {
        LC_ADDRESS = "en_US.UTF-8";
        LC_IDENTIFICATION = "en_US.UTF-8";
        LC_MEASUREMENT = "en_US.UTF-8";
        LC_MONETARY = "en_US.UTF-8";
        LC_NAME = "en_US.UTF-8";
        LC_NUMERIC = "en_US.UTF-8";
        LC_PAPER = "en_US.UTF-8";
        LC_TELEPHONE = "en_US.UTF-8";
        LC_TIME = "en_US.UTF-8";
      };

      nixpkgs.config.allowUnfree = true;

      # Keys and certificates only, as on every other host. Until 2026-12-20
      # greennet left these at the NixOS default (on), so sshd offered
      # password and keyboard-interactive logins to everything that reaches
      # port 22: the WAN input policy drops it, but the home network is
      # accepted whole. In the 31 days of logs before the change every
      # accepted login was publickey. The console still takes a password.
      services.openssh.settings = {
        PasswordAuthentication = false;
        KbdInteractiveAuthentication = false;
      };

      # The disk layout, and the instruction that creates it -- disko owns the
      # fileSystems and swapDevices for this host, so hardware-configuration.nix
      # carries none. Partitions land as /dev/disk/by-partlabel/disk-disk1-*.
      #
      # device is the REPLACEMENT SSD (serial ...ADL...081). The original
      # ...ADI...748 developed uncorrectable media errors and was replaced; note
      # the serials differ by a single letter, so always address these by-id --
      # the kernel's sd* letters swap between boots.
      disko.devices.disk.disk1 = {
        device = "/dev/disk/by-id/ata-Inland_SATA_SSD_IB25ADL0256S00081";
        type = "disk";
        content = {
          type = "gpt";
          partitions = {
            EFI = {
              name = "EFI";
              size = "1G";
              type = "EF00";
              content = {
                type = "filesystem";
                format = "vfat";
                mountpoint = "/boot";
                mountOptions = [
                  "fmask=0077"
                  "dmask=0077"
                ];
              };
            };
            root = {
              name = "root";
              # disko sizes are integer + K/M/G/T/P, or "100%" -- no decimals.
              # 1G ESP + 228G root leaves ~9.4G for swap on this 238.5G disk,
              # close to the 8.8G the original layout had.
              size = "228G";
              content = {
                type = "filesystem";
                format = "ext4";
                mountpoint = "/";
              };
            };
            swap = {
              name = "swap";
              size = "100%";
              content = {
                type = "swap";
              };
            };
          };
        };
      };
    };
  };
}
