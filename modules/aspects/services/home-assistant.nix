# Home Assistant's names.
#
# The VM itself is not managed by this repo -- it is HAOS, which updates itself
# and is looked after with backups. What is managed here is how the rest of the
# estate refers to it.
#
# Both halves of an eventual external-access setup live in this one file: the
# local records below, and the Cloudflare record that would sit beside them.
# Attaching the aspect to greennet places the record on the machine that
# answers DNS, and would place any terranix content in the account-wide stack.
{ den, ... }:
let
  ipam = import ../../../ipam;
  home = ipam.networks.home;
  ha = ipam.reservationByName home "home-assistant";

  # Derived from the MAC the lease is keyed on, so the address cannot drift
  # from the reservation. Valid because the VM is set to EUI-64 address
  # generation; see ipam/default.nix.
  haUla = ipam.ulaOf home ha;

  addresses = {
    a = [ ha.ipAddress ];
    aaaa = [ haUla ];
  };
in
{
  den.aspects.home-assistant-dns = {
    dns = {
      # The internal name, in a zone that exists nowhere but here.
      records."ha.lan.greencappuccino.net" = addresses;

      # The public-looking name, answered locally. greencappuccino.net stays
      # Cloudflare's zone; this rewrites exactly one name inside it for
      # clients asking greennet, and nothing else about the zone changes.
      overrides."ha.greencappuccino.net" = addresses;
    };
  };
}
