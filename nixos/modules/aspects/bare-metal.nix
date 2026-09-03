# Physical machines: UEFI firmware we own, so systemd-boot writes its own entries
# rather than GRUB's removable-media fallback that the cloud images need.
#
# Deliberately not fleet-wide -- hosts select it (see modules/hosts.nix). GRUB is
# never configured for these hosts, so there is no bootloader conflict to assert
# on.
{
  den.aspects.bare-metal.nixos = {
    boot.loader.systemd-boot.enable = true;
    boot.loader.efi.canTouchEfiVariables = true;
  };
}
