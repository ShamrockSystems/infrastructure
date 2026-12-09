# helianthus-oci-a1flex4-24-000: the OCI A1.Flex VM. The fleet's aarch64
# builder (the NUT Pis build here). Transit Tracker API moved to hellebore in
# 2026-12 (modules/kubernetes/apps/transit-tracker.nix).
{ den, ... }:
{
  den.aspects.helianthus-oci-a1flex4-24-000 = {
    includes = [
      den.aspects.cloud-vm
    ];
    nixos.imports = [ ./_hardware-configuration.nix ];
  };
}
