# shamrock.systems -- 44 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    shamrock_systems__dmarc_txt = {
      zone_id = zones."shamrock.systems";
      name = "_dmarc.shamrock.systems";
      type = "TXT";
      content = "v=DMARC1; p=none; rua=mailto:admin@shamrock.systems";
      ttl = 1;
    };
    shamrock_systems__github_challenge_shamrockteam_txt = {
      zone_id = zones."shamrock.systems";
      name = "_github-challenge-shamrockteam.shamrock.systems";
      type = "TXT";
      content = "4f85dd794b";
      ttl = 1;
    };
    shamrock_systems_cf2024_1__domainkey_txt = {
      zone_id = zones."shamrock.systems";
      name = "cf2024-1._domainkey.shamrock.systems";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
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
    shamrock_systems_root_mx_52321b = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "MX";
      content = "linda.mx.cloudflare.net";
      ttl = 1;
      priority = 78;
    };
    shamrock_systems_root_mx_63cac3 = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "MX";
      content = "isaac.mx.cloudflare.net";
      ttl = 1;
      priority = 89;
    };
    shamrock_systems_root_mx_66d529 = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "MX";
      content = "amir.mx.cloudflare.net";
      ttl = 1;
      priority = 4;
    };
    shamrock_systems_root_txt_76a0a4 = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "TXT";
      content = "v=spf1 include:_spf.mx.cloudflare.net ~all";
      ttl = 1;
    };
    shamrock_systems_root_txt_94f8a1 = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "TXT";
      content = "MS=ms21713625";
      ttl = 3600;
    };
  };
}
