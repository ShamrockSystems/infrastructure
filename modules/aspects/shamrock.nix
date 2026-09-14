# The shamrock user. Replaces home-manager/home.nix.
#
# The `user` class (den.batteries.os-user, auto-activated) forwards straight into
# users.users.shamrock.*, so `packages` here is the old `home.packages`.
{ inputs, den, ... }:
{
  den.aspects.shamrock = {
    includes = [
      den.batteries.define-user # isNormalUser + home directory
      den.batteries.primary-user # wheel group
    ];

    user =
      { pkgs, ... }:
      {
        # Configured nushell built by nix-wrapper-modules. Not
        # den.batteries.user-shell: that would set programs.<shell>.enable and
        # point at the unwrapped package.
        shell = import ../../wrappers/nushell.nix inputs pkgs;

        # Shared with the Arista config so the two cannot drift.
        openssh.authorizedKeys.keys = [ (import ../../keys).shamrock ];

        packages = with pkgs; [
          fastfetch
          carapace
          bat
          zoxide

          # utils
          ripgrep
          jq
          yq-go

          btop
          iotop
          iftop

          # system call monitoring
          strace
          ltrace
          lsof
        ];
      };
  };
}
