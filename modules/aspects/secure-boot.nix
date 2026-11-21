# Secure Boot through lanzaboote, opt-in per bare-metal host (include it next
# to ./bare-metal.nix). lanzaboote replaces systemd-boot's install step: it
# builds a signed unified kernel image per generation and keeps systemd-boot
# itself as the signed menu.
#
# Keys are made on the host, never in the repo or the store:
#
#   1. Install with this aspect already included. The first generation goes
#      onto the ESP unsigned (allowUnsigned defaults to on while keys are
#      auto-generated), so the installer needs no keys.
#   2. First boot: generate-sb-keys creates the PK/KEK/db bundle under
#      /var/lib/sbctl and every later generation is signed with it.
#   3. prepare-sb-auto-enroll stages the keys for systemd-boot, which writes
#      them into the firmware on the next reboot. This only works while the
#      firmware is in *setup mode* (no PK enrolled) -- clear the keys in the
#      BIOS first if a vendor PK is present.
#   4. Turn Secure Boot on in the BIOS. On Gigabyte boards the Secure Boot
#      menu is hidden until CSM is disabled.
#
# Microsoft's keys are enrolled alongside ours (the module's default). Without
# them, option ROMs signed by Microsoft -- GPU firmware in particular -- stop
# loading, and a headless box with a dark GPU and no network ROM is very hard
# to get back into. `sbctl status` and `bootctl status` show where a host is.
#
# /var/lib/sbctl is the only copy of the signing key. Losing it is not fatal
# (clear the firmware keys, let the host regenerate and re-enroll), but a
# host reinstalled from scratch starts over from step 1.
{ inputs, ... }:
{
  den.aspects.secure-boot.nixos =
    { lib, pkgs, ... }:
    {
      imports = [ inputs.lanzaboote.nixosModules.lanzaboote ];

      # lanzaboote does systemd-boot's install step itself; bare-metal.nix's
      # systemd-boot.enable would race it for the ESP.
      boot.loader.systemd-boot.enable = lib.mkForce false;

      boot.lanzaboote = {
        enable = true;
        pkiBundle = "/var/lib/sbctl";
        autoGenerateKeys.enable = true;
        autoEnrollKeys.enable = true;
      };

      environment.systemPackages = [ pkgs.sbctl ];
    };
}
