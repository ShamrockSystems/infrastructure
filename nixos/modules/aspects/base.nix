# Everything the four VPSes share. Previously copy-pasted across four
# hosts/*/configuration.nix files; written once here.
{
  den.schema.host.includes = [
    (
      { host, ... }:
      {
        nixos =
          {
            modulesPath,
            lib,
            pkgs,
            ...
          }:
          {
            imports = [
              (modulesPath + "/installer/scan/not-detected.nix")
              (modulesPath + "/profiles/qemu-guest.nix")
            ];

            swapDevices = [
              {
                device = "/swapfile";
                size = host.swapSizeGB * 1024;
              }
            ];

            boot.loader.grub = {
              # no need to set devices, disko will add all devices that have a EF02 partition to the list already
              # devices = [ ];
              efiSupport = true;
              efiInstallAsRemovable = true;
            };

            services.openssh.enable = true;

            environment.systemPackages = map lib.lowPrio [
              pkgs.curl
              pkgs.gitMinimal
            ];

            security.sudo.wheelNeedsPassword = false;

            nix = {
              settings = {
                # Enable flakes and new 'nix' command
                experimental-features = "nix-command flakes";
                # Opinionated: disable global registry
                flake-registry = "";

                substituters = [
                  "https://cache.nixos.org"
                ];
              };
              # Opinionated: disable channels
              channel.enable = false;
            };

            system.stateVersion = "25.05";
          };
      }
    )
  ];
}
