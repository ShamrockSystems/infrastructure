# forging.cc -- 6 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    forging_cc__github_pages_challenge_greencappuccino_txt = {
      zone_id = zones."forging.cc";
      name = "_github-pages-challenge-greencappuccino.forging.cc";
      type = "TXT";
      content = "f3a81fcc35843689d5ade791730c5f";
      ttl = 1;
    };
    forging_cc_root_cname = {
      zone_id = zones."forging.cc";
      name = "forging.cc";
      type = "CNAME";
      content = "greencappuccino.github.io";
      ttl = 1;
      proxied = false;
    };
    forging_cc_root_txt = {
      zone_id = zones."forging.cc";
      name = "forging.cc";
      type = "TXT";
      content = "tcpshield-network-verification=BFAP5BNSMGJX7EPP7PD4W2WAVTGTEUN4SAVVG7CXHUUF4F72KOXUYRQ4JFVBMPLDI4CHTGQPC3ARPMXQ35FJJRBGJR5EISJX6M36Y6I=";
      ttl = 1;
    };
    forging_cc_www_cname = {
      zone_id = zones."forging.cc";
      name = "www.forging.cc";
      type = "CNAME";
      content = "forging.cc";
      ttl = 1;
      proxied = false;
    };
  };
}
