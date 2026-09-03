# What genuinely every host in the fleet gets, cloud VM or bare metal.
#
# Anything platform-shaped -- bootloader, swap, virtualisation profile -- lives
# in ./cloud-vm.nix or ./bare-metal.nix instead, because those differ between a
# qemu guest booting via GRUB and an appliance booting via systemd-boot.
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
            ];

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

            # Per-host: pinned to the release each machine was first installed
            # from, and never bumped. See modules/hosts.nix.
            system.stateVersion = host.stateVersion;
          };
      }
    )
  ];
}
