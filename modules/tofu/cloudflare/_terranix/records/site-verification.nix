# Domain ownership proofs.
#
# Records that exist only so a third party will believe we control the zone.
# They carry no routing meaning and nothing breaks if a stale one lingers --
# but they are worth keeping visible rather than scattered, because each one is
# a standing grant to someone: Google Search Console and Microsoft 365 here.
let
  zones = import ../../_zones.nix;
in
{
  resource.cloudflare_dns_record = {
    greencappuccino_net_google_verification = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "TXT";
      content = "google-site-verification=lZZtnaSx4HQ3MHXgAVydCGZNJOkqmEQYgKEJZrOIdTI";
      ttl = 1;
    };
    greencappuccino_net_ms_verification = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "TXT";
      content = "MS=ms58679086";
      ttl = 1;
    };
    shamrock_systems_ms_verification = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "TXT";
      content = "MS=ms21713625";
      ttl = 3600;
    };
  };
}
