# SendGrid sender authentication.
#
# Two zones send through SendGrid. Each needs a branded link CNAME (the em####
# record, which is what recipients see in click-tracked URLs) and the two DKIM
# selectors SendGrid signs with.
#
# All five point at u21509169.wl170.sendgrid.net -- one SendGrid subuser serving
# both domains -- so rotating that subuser means changing every record here.
let
  zones = import ../../_zones.nix;
in
{
  resource.cloudflare_dns_record = {
    greencappuccino_net_em5561_cname = {
      zone_id = zones."greencappuccino.net";
      name = "em5561.greencappuccino.net";
      type = "CNAME";
      content = "u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    greencappuccino_net_s1__domainkey_cname = {
      zone_id = zones."greencappuccino.net";
      name = "s1._domainkey.greencappuccino.net";
      type = "CNAME";
      content = "s1.domainkey.u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    greencappuccino_net_s2__domainkey_cname = {
      zone_id = zones."greencappuccino.net";
      name = "s2._domainkey.greencappuccino.net";
      type = "CNAME";
      content = "s2.domainkey.u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    shamrock_systems_em2895_cname = {
      zone_id = zones."shamrock.systems";
      name = "em2895.shamrock.systems";
      type = "CNAME";
      content = "u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    shamrock_systems_s1__domainkey_cname = {
      zone_id = zones."shamrock.systems";
      name = "s1._domainkey.shamrock.systems";
      type = "CNAME";
      content = "s1.domainkey.u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    shamrock_systems_s2__domainkey_cname = {
      zone_id = zones."shamrock.systems";
      name = "s2._domainkey.shamrock.systems";
      type = "CNAME";
      content = "s2.domainkey.u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
  };
}
