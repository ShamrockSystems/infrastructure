# Incus on greennet: the hypervisor for the Home Assistant OS VM.
#
# Deliberately minimal. There is no incus-managed network here -- instances
# attach to `br-home`, which systemd-networkd owns (see router/networkd.nix).
# An incus-managed bridge would bring its own dnsmasq and its own nftables
# table, and greennet already has a DHCP server and a hand-written ruleset
# whose stop action flushes every table on the box. Keeping incus out of both
# means there is nothing for the two to fight over.
#
# Instances themselves are not declarative -- preseed covers pools, networks,
# profiles and projects, but not instances. The shape of the VM therefore lives
# in the `home-assistant` profile below, and creating it from that profile is
# `just ha-provision` (see ../../incus/home-assistant.nix).
{
  den.aspects.incus.nixos =
    { ... }:
    let
      ipam = import ../../ipam;
      home = ipam.networks.home;

      # The same entry Kea reserves a lease from, so the MAC that IPAM promises
      # is by construction the MAC the VM boots with.
      ha = ipam.reservationByName home "home-assistant";
    in
    {
      virtualisation.incus = {
        enable = true;

        # Re-applied on every activation; it updates existing entities rather
        # than failing on them, so this stays the source of truth.
        preseed = {
          # `dir` rather than btrfs/lvm: one VM, no snapshot story to speak of
          # (HAOS carries its own A/B update scheme), and a plain directory
          # keeps the root disk a file you can reach with ordinary tools.
          storage_pools = [
            {
              name = "default";
              driver = "dir";
              config.source = "/var/lib/incus/storage-pools/default";
            }
          ];

          profiles = [
            {
              name = "default";
              devices.root = {
                path = "/";
                pool = "default";
                type = "disk";
              };
            }

            {
              name = "home-assistant";
              config = {
                # Incus otherwise only restores an instance's last state. A home
                # automation hub should come back after a power cut whatever it
                # happened to be doing when the power went.
                "boot.autostart" = "true";
                "limits.cpu" = "2";
                "limits.memory" = "4GiB";
                # HAOS's bootloader is not signed for the Microsoft keys, so
                # OVMF has to come up with secure boot off or the VM never
                # reaches a boot device at all.
                "security.secureboot" = "false";
              };
              devices = {
                root = {
                  path = "/";
                  pool = "default";
                  type = "disk";
                  size = "32GiB";
                };
                # Bridged onto the home segment rather than macvlan: macvlan
                # cannot talk to its own host, and here the host is the default
                # gateway.
                eth0 = {
                  type = "nic";
                  nictype = "bridged";
                  parent = home.interface;
                  name = "eth0";
                  hwaddr = ha.hwAddress;
                };
              };
            }
          ];
        };
      };

      # So `incus` works without sudo for the operator.
      users.users.shamrock.extraGroups = [ "incus-admin" ];
    };
}
