# The fleet. Everything these hosts have in common lives in ./aspects; the only
# per-host facts are the platform, the swap size, the stateVersion, and the
# hardware scan.
#
# `swapSizeGB` and `stateVersion` are freeform host attributes -- aspects read
# them back off `host`. stateVersion is pinned to the release each machine was
# first installed from and must never be bumped.
{ den, ... }:
{
  den.hosts.x86_64-linux = {
    helianthus-gcp-e2micro-000 = {
      stateVersion = "25.05";
      swapSizeGB = 6;
      users.shamrock = { };
    };
    helianthus-oci-e2-1micro-000 = {
      stateVersion = "25.05";
      swapSizeGB = 8;
      users.shamrock = { };
    };
    helianthus-oci-e2-1micro-001 = {
      stateVersion = "25.05";
      swapSizeGB = 8;
      users.shamrock = { };
    };

    # Bare-metal home network appliance. No swapSizeGB: it swaps to a partition
    # declared by its own hardware-configuration.nix, not to a file.
    greennet = {
      stateVersion = "26.05";
      users.shamrock = { };
    };
  };

  den.hosts.aarch64-linux.helianthus-oci-a1flex4-24-000 = {
    stateVersion = "25.05";
    swapSizeGB = 8;
    users.shamrock = { };
  };

  # NUT nodes: Pi Zero 2 Ws beside the UPSes (see ./aspects/nut-node.nix).
  # `ups` is freeform, like swapSizeGB: the name upsd serves it under, which
  # is also what Home Assistant shows. Each also needs a peer entry in
  # ipam.networks.shamrock-power, and a `pis` entry in the justfile.
  den.hosts.aarch64-linux.nut-office = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "office-shelf";
      description = "CyberPower SL750U, office network shelf";
    };
  };

  # Den creates den.aspects.<hostname> from each declaration above; these extend
  # it with the host's own nixos-generate-config output and its platform aspect.
  #
  # The platform aspect is selected per host rather than applied fleet-wide, so
  # greennet never sees the cloud images' GRUB/qemu-guest/swapfile settings.
  den.aspects.helianthus-gcp-e2micro-000 = {
    includes = [ den.aspects.cloud-vm ];
    nixos.imports = [ ../hosts/helianthus-gcp-e2micro-000/hardware-configuration.nix ];
  };
  den.aspects.helianthus-oci-e2-1micro-000 = {
    includes = [ den.aspects.cloud-vm ];
    nixos.imports = [ ../hosts/helianthus-oci-e2-1micro-000/hardware-configuration.nix ];
  };
  den.aspects.helianthus-oci-e2-1micro-001 = {
    includes = [ den.aspects.cloud-vm ];
    nixos.imports = [ ../hosts/helianthus-oci-e2-1micro-001/hardware-configuration.nix ];
  };
  den.aspects.helianthus-oci-a1flex4-24-000 = {
    includes = [
      den.aspects.cloud-vm
      den.aspects.transit-tracker-api
    ];
    nixos.imports = [ ../hosts/helianthus-oci-a1flex4-24-000/hardware-configuration.nix ];
  };

  den.aspects.nut-office.includes = [ den.aspects.nut-node ];

  # greennet's aspect (platform include + hardware import) lives in
  # ./aspects/greennet.nix, since it carries real host config beyond wiring.
}
