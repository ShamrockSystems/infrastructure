# The cloud VPS platform: a qemu guest on a single virtual disk, booting through
# GRUB, swapping to a file.
#
# Opt-in per host (see modules/hosts.nix) so bare-metal appliances don't inherit
# any of it -- putting these GRUB settings on a systemd-boot machine is how you
# end up with something that doesn't come back after a reboot.
{ den, ... }:
{
  den.aspects.cloud-vm = {
    includes = [
      den.aspects.cloud-vm-disk

      # CI deploys every cloud VM (./deploy-target.nix). They see CI from the
      # home's dynamic public address, so the key is not pinned to a source.
      den.aspects.deploy-target
      { nixos.shamrock.deployTarget.restrictFrom = false; }

      # Agent access (./agent-access.nix): read-only `agent-ro`, and the
      # Tier 2 CA for `just agent-grant <host>`. herdr reaches them straight
      # over the internet (its aliases in services/herdr/_guest.nix), from
      # the home's dynamic public address, so as with the deploy key the
      # key (or a short-lived certificate) alone decides.
      den.aspects.agent-ro

      # swapfile size is per host, so this piece needs the host context
      (
        { host, ... }:
        {
          nixos.swapDevices = [
            {
              device = "/swapfile";
              size = host.swapSizeGB * 1024;
            }
          ];
        }
      )
    ];

    nixos =
      { modulesPath, ... }:
      {
        imports = [
          (modulesPath + "/profiles/qemu-guest.nix")
        ];

        boot.loader.grub = {
          # no need to set devices, disko will add all devices that have a EF02 partition to the list already
          # devices = [ ];
          efiSupport = true;
          efiInstallAsRemovable = true;
        };
      };
  };
}
