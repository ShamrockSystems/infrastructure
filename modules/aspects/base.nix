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

              # Nothing used to clean the store. By 2026-11-23 dandelion0 held
              # 42 system generations back to May, each pinning its own CUDA,
              # llama.cpp and Strata builds: /nix was 88 GB of its 108 GB root
              # SSD, and a deploy failed with "No space left on device". The
              # SSD also backs herdr's home share, so the agents ran short too.
              #
              # Weekly, keep two weeks of generations to roll back to, then
              # hard-link identical files across what remains.
              gc = {
                automatic = true;
                dates = "weekly";
                options = "--delete-older-than 14d";
                randomizedDelaySec = "1h";
              };
              # nixpkgs doesn't order nix-optimise after nix-gc, so it is
              # scheduled three hours after the GC's Monday 00:00 (+ up to 1h)
              # rather than hard-linking paths the GC is about to delete.
              optimise = {
                automatic = true;
                dates = [ "Mon 03:00" ];
              };
            };

            # Per-host: pinned to the release each machine was first installed
            # from, and never bumped. See modules/hosts.nix.
            system.stateVersion = host.stateVersion;
          };
      }
    )
  ];
}
