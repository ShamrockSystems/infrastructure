# Den entrypoint: wires the framework in, applies the two NixOS modules that
# every host in this fleet needs, and hands every module the repo's data.
{ inputs, den, ... }:
{
  # The repo's sources of truth, as module arguments, so any file under
  # modules/ can take `{ ipam, keys, secrets, ... }:` instead of counting
  # `../` back to the root. A nested nixos module closes over the file's
  # argument; nothing here enters the NixOS module system itself.
  #   ipam     the address plan (../ipam)
  #   keys     public SSH keys (../keys)
  #   secrets  the sops tree, as a path: `sopsFile = secrets + "/hosts/<h>.yaml"`
  _module.args = {
    ipam = import ../ipam;
    keys = import ../keys;
    secrets = ../secrets;
  };

  # The address plan, as a flake output, so it is consumable outside this repo:
  #   nix eval .#ipam.networks.shamrock-cluster.ipv4
  flake.ipam = import ../ipam;

  imports = [
    inputs.den.flakeModule

    # flake.packages has many producers -- each area defines its packages in
    # the module beside its code, and the tofu policy adds one per stack -- so
    # it needs an option with merge semantics rather than the default
    # unique-value one.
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
