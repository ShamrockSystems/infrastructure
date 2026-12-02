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

    # The rack's GPU node, captured from a manual 25.11 install. No
    # swapSizeGB: it swaps to a partition in its hardware-configuration.nix.
    # Its aspect is ./aspects/dandelion0.nix.
    dandelion0 = {
      stateVersion = "25.11";
      users.shamrock = { };
    };

    # Rack compute node 0, installed fresh from the 26.05 minimal ISO over an
    # old Talos install. No swap at all (Kubernetes): it is the first node of
    # the hellebore cluster (ipam.kubernetes.clusters.hellebore). Its aspect
    # is ./aspects/hellebore0.nix; `hellebore` is read by
    # ./aspects/hellebore-node.nix.
    hellebore0 = {
      stateVersion = "26.05";
      users.shamrock = { };
      hellebore = {
        trunkMac = "1a:4b:24:aa:f6:ae";
        storageMac = "1a:4b:24:aa:f6:ad";
        nvme = "nvme-CT500P310SSD8_25184FE99A10";
      };
    };

    # Rack compute node 1, installed from the 26.05 minimal ISO over an old
    # install, like hellebore0, and joined to the hellebore cluster. Its
    # aspect is ./aspects/hellebore1.nix. MACs confirmed by LLDP from the live ISO.
    hellebore1 = {
      stateVersion = "26.05";
      users.shamrock = { };
      hellebore = {
        trunkMac = "1a:4b:24:aa:a8:a7";
        storageMac = "1a:4b:24:aa:a8:a6";
        nvme = "nvme-CT500P310SSD8_25184FE9A0B9";
      };
    };

    # Rack compute node 2, installed from the 26.05 minimal ISO like the other
    # two. Not in the hellebore cluster yet: it joins after it is up (an etcd
    # member add, see ipam.kubernetes). Its aspect is ./aspects/hellebore2.nix.
    # MACs confirmed by LLDP from the live ISO.
    hellebore2 = {
      stateVersion = "26.05";
      users.shamrock = { };
      hellebore = {
        trunkMac = "1a:4b:24:aa:f6:bc";
        storageMac = "1a:4b:24:aa:f6:bb";
        nvme = "nvme-CT500P310SSD8_25184FE99930";
      };
    };
  };

  den.hosts.aarch64-linux.helianthus-oci-a1flex4-24-000 = {
    stateVersion = "25.05";
    swapSizeGB = 8;
    users.shamrock = { };
  };

  # NUT nodes: Pi Zero 2 Ws beside the UPSes (see ./aspects/nut-node.nix).
  # `ups` is freeform, like swapSizeGB: the name upsd serves it under, which
  # is also what Home Assistant shows. Each also needs a `members` or `peers`
  # entry in ipam.networks.shamrock-power, an SD image in ./outputs.nix, and a
  # `pis` entry in the justfile.
  den.hosts.aarch64-linux.nut-office = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "office-shelf";
      description = "CyberPower SL750U, office network shelf";
    };
  };

  # The rack's two, cabled to the Arista on VLAN 62. `secondaries` adds the
  # NUT user that upsmon on the servers each UPS feeds logs in as.
  den.hosts.aarch64-linux.nut-rack-2200 = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "rack-2200";
      description = "Tripp Lite SMART2200RM2U, server rack";
      secondaries = true;
    };
  };
  den.hosts.aarch64-linux.nut-rack-1500 = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "rack-1500";
      description = "Tripp Lite SMART1500RM2U, server rack";
      secondaries = true;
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
  den.aspects.nut-rack-2200.includes = [ den.aspects.nut-node ];
  den.aspects.nut-rack-1500.includes = [ den.aspects.nut-node ];

  # greennet's aspect (platform include + hardware import) lives in
  # ./aspects/greennet.nix, since it carries real host config beyond wiring.
}
