# helianthus-oci-e2-1micro-000: a cloud VM (see modules/hosts.nix for which cloud and shape).
{ den, ... }:
{
  den.aspects.helianthus-oci-e2-1micro-000 = {
    includes = [ den.aspects.cloud-vm ];
    nixos.imports = [ ./_hardware-configuration.nix ];
  };
}
