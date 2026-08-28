{
  inputs = {
    determinate.url = "https://flakehub.com/f/DeterminateSystems/determinate/*";
    nixpkgs.url = "https://flakehub.com/f/NixOS/nixpkgs/0.2605";
    disko = {
      url = "https://flakehub.com/f/nix-community/disko/1.12";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    home-manager = {
      url = "https://flakehub.com/f/nix-community/home-manager/0.2605";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      determinate,
      nixpkgs,
      disko,
      home-manager,
      ...
    }@inputs:
    let
      inherit (self) outputs;
      # Supported systems for your flake packages, shell, etc.
      systems = [
        "aarch64-linux"
        "x86_64-linux"
      ];
      # This is a function that generates an attribute by calling a function you
      # pass to it, with each system as an argument
      forAllSystems = nixpkgs.lib.genAttrs systems;
    in
    {
      packages = forAllSystems (system: import ./pkgs nixpkgs.legacyPackages.${system});
      nixosConfigurations = {
        helianthus-gcp-e2micro-000 = nixpkgs.lib.nixosSystem {
          modules = [
            disko.nixosModules.disko
            determinate.nixosModules.default
            home-manager.nixosModules.default
            {
              home-manager.useGlobalPkgs = true;
              home-manager.useUserPackages = true;
              home-manager.extraSpecialArgs = { inherit inputs outputs; };
              home-manager.users.shamrock = import ./home-manager/home.nix;
            }
            ./hosts/helianthus-gcp-e2micro-000/configuration.nix
            ./hosts/helianthus-gcp-e2micro-000/hardware-configuration.nix
          ];
        };
        helianthus-oci-e2-1micro-000 = nixpkgs.lib.nixosSystem {
          modules = [
            disko.nixosModules.disko
            determinate.nixosModules.default
            home-manager.nixosModules.default
            {
              home-manager.useGlobalPkgs = true;
              home-manager.useUserPackages = true;
              home-manager.extraSpecialArgs = { inherit inputs outputs; };
              home-manager.users.shamrock = import ./home-manager/home.nix;
            }
            ./hosts/helianthus-oci-e2-1micro-000/configuration.nix
            ./hosts/helianthus-oci-e2-1micro-000/hardware-configuration.nix
          ];
        };
        helianthus-oci-e2-1micro-001 = nixpkgs.lib.nixosSystem {
          modules = [
            disko.nixosModules.disko
            determinate.nixosModules.default
            home-manager.nixosModules.default
            {
              home-manager.useGlobalPkgs = true;
              home-manager.useUserPackages = true;
              home-manager.extraSpecialArgs = { inherit inputs outputs; };
              home-manager.users.shamrock = import ./home-manager/home.nix;
            }
            ./hosts/helianthus-oci-e2-1micro-001/configuration.nix
            ./hosts/helianthus-oci-e2-1micro-001/hardware-configuration.nix
          ];
        };
        helianthus-oci-a1flex4-24-000 = nixpkgs.lib.nixosSystem {
          modules = [
            disko.nixosModules.disko
            determinate.nixosModules.default
            home-manager.nixosModules.default
            {
              home-manager.useGlobalPkgs = true;
              home-manager.useUserPackages = true;
              home-manager.extraSpecialArgs = { inherit inputs outputs; };
              home-manager.users.shamrock = import ./home-manager/home.nix;
            }
            ./hosts/helianthus-oci-a1flex4-24-000/configuration.nix
            ./hosts/helianthus-oci-a1flex4-24-000/hardware-configuration.nix
          ];
        };
      };
    };
}
