# Default disk layout for the cloud VPSes: GPT with a BIOS-boot (EF02) stub, a
# 500M ESP, and one LVM PV filling the rest with a single ext4 root LV.
#
# This suits the single-virtual-disk, /dev/sda, boot-either-way shape that GCP
# and OCI images have. It is deliberately *opt-in* per host rather than applied
# fleet-wide, so bare-metal machines (multiple disks, different partitioning)
# can pick their own layout.
#
# Note: nixos-rebuild never re-runs disko -- this only matters at install time.
{
  den.aspects.cloud-vm-disk.nixos =
    { lib, ... }:
    {
      disko.devices = {
        disk.disk1 = {
          device = lib.mkDefault "/dev/sda";
          type = "disk";
          content = {
            type = "gpt";
            partitions = {
              boot = {
                name = "boot";
                size = "1M";
                type = "EF02";
              };
              esp = {
                name = "ESP";
                size = "500M";
                type = "EF00";
                content = {
                  type = "filesystem";
                  format = "vfat";
                  mountpoint = "/boot";
                };
              };
              root = {
                name = "root";
                size = "100%";
                content = {
                  type = "lvm_pv";
                  vg = "pool";
                };
              };
            };
          };
        };
        lvm_vg = {
          pool = {
            type = "lvm_vg";
            lvs = {
              root = {
                size = "100%FREE";
                content = {
                  type = "filesystem";
                  format = "ext4";
                  mountpoint = "/";
                  mountOptions = [
                    "defaults"
                  ];
                };
              };
            };
          };
        };
      };
    };
}
