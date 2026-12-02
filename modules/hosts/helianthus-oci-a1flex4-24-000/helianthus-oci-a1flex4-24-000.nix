# helianthus-oci-a1flex4-24-000: the OCI A1.Flex VM. Runs the Transit Tracker
# API, and is the fleet's aarch64 builder (the NUT Pis build here).
{ den, ... }:
{
  den.aspects.helianthus-oci-a1flex4-24-000 = {
    includes = [
      den.aspects.cloud-vm
      den.aspects.transit-tracker-api
    ];
    nixos.imports = [ ./_hardware-configuration.nix ];
  };
}
