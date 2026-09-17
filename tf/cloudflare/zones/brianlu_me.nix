# brianlu.me -- 7 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    brianlu_me_root_cname = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "CNAME";
      content = "greencappuccino.github.io";
      ttl = 1;
      proxied = false;
    };
    brianlu_me_root_mx_0b4930 = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "MX";
      content = "route3.mx.cloudflare.net";
      ttl = 1;
      priority = 63;
    };
    brianlu_me_root_mx_791600 = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "MX";
      content = "route1.mx.cloudflare.net";
      ttl = 1;
      priority = 63;
    };
    brianlu_me_root_mx_fb90c5 = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "MX";
      content = "route2.mx.cloudflare.net";
      ttl = 1;
      priority = 79;
    };
    brianlu_me_root_txt = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "TXT";
      content = "v=spf1 include:_spf.mx.cloudflare.net ~all";
      ttl = 1;
    };
    brianlu_me_cf2024_1__domainkey_txt = {
      zone_id = zones."brianlu.me";
      name = "cf2024-1._domainkey.brianlu.me";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
    };
    brianlu_me_www_cname = {
      zone_id = zones."brianlu.me";
      name = "www.brianlu.me";
      type = "CNAME";
      content = "greencappuccino.github.io";
      ttl = 1;
      proxied = false;
    };
  };
}
