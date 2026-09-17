# torad.cc -- 1 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    torad_cc___cname = {
      zone_id = zones."torad.cc";
      name = "*.torad.cc";
      type = "CNAME";
      content = "k8s-proxy.shamrock.systems";
      ttl = 1;
      proxied = true;
    };
  };
}
