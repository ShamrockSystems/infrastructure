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

                # Hard-link identical files as each path is added, not in a
                # periodic `nix-optimise` pass. The pass rewrites files that
                # already exist: on 2026-11-30 the Monday 03:00 run relinked
                # the herdr MicroVM's openssh, which the guest reads live from
                # the host /nix/store over virtiofs. sshd stayed up but every
                # connection died before the banner until the VM restarted.
                # Paths are linked here before any guest can see them.
                auto-optimise-store = true;
              };
              # Opinionated: disable channels
              channel.enable = false;

              # Nothing used to clean the store. By 2026-11-23 dandelion0 held
              # 42 system generations back to May, each pinning its own CUDA,
              # llama.cpp and Strata builds: /nix was 88 GB of its 108 GB root
              # SSD, and a deploy failed with "No space left on device". The
              # SSD also backs herdr's home share, so the agents ran short too.
              #
              # Weekly, keep two weeks of generations to roll back to.
              gc = {
                automatic = true;
                dates = "weekly";
                options = "--delete-older-than 14d";
                randomizedDelaySec = "1h";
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
