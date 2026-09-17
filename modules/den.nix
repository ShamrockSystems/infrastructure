# Den entrypoint: wires the framework in and applies the two NixOS modules that
# every host in this fleet needs.
{ inputs, den, ... }:
{
  imports = [
    inputs.den.flakeModule

    # flake.packages has two producers -- modules/outputs.nix and the terranix
    # instantiate policy -- so it needs an option with merge semantics rather
    # than the default unique-value one.
    inputs.den.flakeOutputs.packages
  ];

  # networking.hostName from host.hostName, for every host.
  den.default.includes = [ den.batteries.hostname ];

  # den.schema.host applies to hosts only -- unlike den.default, which also
  # reaches users and homes.
  den.schema.host.includes = [
    {
      nixos.imports = [
        inputs.disko.nixosModules.disko
        inputs.determinate.nixosModules.default
      ];
    }
  ];
}
