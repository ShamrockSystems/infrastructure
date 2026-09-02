# The fleet. Everything these hosts have in common lives in ./aspects; the only
# per-host facts are the platform, the swap size, and the hardware scan.
#
# `swapSizeGB` is a freeform host attribute -- aspects read it back off `host`.
{ den, ... }:
{
  den.hosts.x86_64-linux = {
    helianthus-gcp-e2micro-000 = {
      swapSizeGB = 6;
      users.shamrock = { };
    };
    helianthus-oci-e2-1micro-000 = {
      swapSizeGB = 8;
      users.shamrock = { };
    };
    helianthus-oci-e2-1micro-001 = {
      swapSizeGB = 8;
      users.shamrock = { };
    };
  };

  den.hosts.aarch64-linux.helianthus-oci-a1flex4-24-000 = {
    swapSizeGB = 8;
    users.shamrock = { };
  };

  # Den creates den.aspects.<hostname> from each declaration above; these extend
  # it with the host's own nixos-generate-config output and the disk layout it
  # was installed with.
  #
  # cloud-vm-disk is selected per host rather than applied fleet-wide, so a
  # bare-metal machine added later just doesn't include it.
  den.aspects.helianthus-gcp-e2micro-000 = {
    includes = [ den.aspects.cloud-vm-disk ];
    nixos.imports = [ ../hosts/helianthus-gcp-e2micro-000/hardware-configuration.nix ];
  };
  den.aspects.helianthus-oci-e2-1micro-000 = {
    includes = [ den.aspects.cloud-vm-disk ];
    nixos.imports = [ ../hosts/helianthus-oci-e2-1micro-000/hardware-configuration.nix ];
  };
  den.aspects.helianthus-oci-e2-1micro-001 = {
    includes = [ den.aspects.cloud-vm-disk ];
    nixos.imports = [ ../hosts/helianthus-oci-e2-1micro-001/hardware-configuration.nix ];
  };
  den.aspects.helianthus-oci-a1flex4-24-000 = {
    includes = [ den.aspects.cloud-vm-disk ];
    nixos.imports = [ ../hosts/helianthus-oci-a1flex4-24-000/hardware-configuration.nix ];
  };
}
