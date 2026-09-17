# highoakrobotics.com -- 6 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    highoakrobotics_com___cname = {
      zone_id = zones."highoakrobotics.com";
      name = "*.highoakrobotics.com";
      type = "CNAME";
      content = "highoakrobotics.com";
      ttl = 1;
      proxied = false;
    };
    highoakrobotics_com__github_pages_challenge_highoakrobotics_txt = {
      zone_id = zones."highoakrobotics.com";
      name = "_github-pages-challenge-highoakrobotics.highoakrobotics.com";
      type = "TXT";
      content = "4ee6045f65d8e2a115058c0547dc32";
      ttl = 1;
    };
    highoakrobotics_com_root_cname = {
      zone_id = zones."highoakrobotics.com";
      name = "highoakrobotics.com";
      type = "CNAME";
      content = "highoakrobotics.github.io";
      ttl = 1;
      proxied = false;
    };
    highoakrobotics_com_printer_sidewinder_cname = {
      zone_id = zones."highoakrobotics.com";
      name = "printer-sidewinder.highoakrobotics.com";
      type = "CNAME";
      content = "d23ba1d1-5dfe-48dc-8d78-4e0e07abd8df.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    highoakrobotics_com_test_cname = {
      zone_id = zones."highoakrobotics.com";
      name = "test.highoakrobotics.com";
      type = "CNAME";
      content = "k8s-proxy.shamrock.systems";
      ttl = 1;
      proxied = true;
    };
    highoakrobotics_com_www_cname = {
      zone_id = zones."highoakrobotics.com";
      name = "www.highoakrobotics.com";
      type = "CNAME";
      content = "highoakrobotics.com";
      ttl = 1;
      proxied = false;
    };
  };
}
