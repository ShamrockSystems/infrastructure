# helianthus-oci-a1flex4-24-000: the OCI A1.Flex VM. The fleet's aarch64
# builder (the NUT Pis build here). Transit Tracker API moved to hellebore in
# 2026-12 (modules/kubernetes/apps/transit-tracker.nix).
#
# nixbot's remote builder for aarch64-linux (../../aspects/nix-builder.nix,
# ../nixbot/nixbot.nix), over the internet: CI builds the Pis' systems and
# this host's own here. The VM is 2 OCPUs and 12 GB with 8 GB of swap
# (lscpu, /proc/meminfo, 2026-12-09; the name is from an earlier shape), and
# runs nothing else since Transit Tracker left, so builds get most of it.
{ den, ... }:
{
  den.aspects.helianthus-oci-a1flex4-24-000 = {
    includes = [
      den.aspects.cloud-vm
      den.aspects.nix-builder
    ];
    nixos = {
      imports = [ ./_hardware-configuration.nix ];
      shamrock.nixBuilder = {
        # nixbot comes from the home's dynamic public address (greennet's
        # NAT), as for the deploy key (../../aspects/cloud-vm.nix).
        restrictFrom = false;
        cores = 2;
        # Leaves ~2 GB for sshd, journald and the daemon's own process.
        memoryMax = "10G";
      };
    };
  };
}
