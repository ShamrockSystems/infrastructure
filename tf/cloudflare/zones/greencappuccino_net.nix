# greencappuccino.net -- 23 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    greencappuccino_net__dmarc_txt = {
      zone_id = zones."greencappuccino.net";
      name = "_dmarc.greencappuccino.net";
      type = "TXT";
      content = "v=DMARC1; p=none; rua=mailto:me@greencappuccino.net";
      ttl = 1;
    };
    greencappuccino_net_cf2024_1__domainkey_txt = {
      zone_id = zones."greencappuccino.net";
      name = "cf2024-1._domainkey.greencappuccino.net";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
    };
    greencappuccino_net_dev_mx = {
      zone_id = zones."greencappuccino.net";
      name = "dev.greencappuccino.net";
      type = "MX";
      content = "labmail.devksingh.com";
      ttl = 1;
      priority = 10;
    };
    greencappuccino_net_dev_txt = {
      zone_id = zones."greencappuccino.net";
      name = "dev.greencappuccino.net";
      type = "TXT";
      content = "v=spf1 mx -all";
      ttl = 1;
    };
    greencappuccino_net_em5561_cname = {
      zone_id = zones."greencappuccino.net";
      name = "em5561.greencappuccino.net";
      type = "CNAME";
      content = "u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    greencappuccino_net_root_cname = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "CNAME";
      content = "brianlu.me";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_root_mx_1e6390 = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "MX";
      content = "amir.mx.cloudflare.net";
      ttl = 1;
      priority = 69;
    };
    greencappuccino_net_root_mx_473a8b = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "MX";
      content = "isaac.mx.cloudflare.net";
      ttl = 1;
      priority = 71;
    };
    greencappuccino_net_root_mx_ee4075 = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "MX";
      content = "linda.mx.cloudflare.net";
      ttl = 1;
      priority = 9;
    };
    greencappuccino_net_root_txt_521b55 = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "TXT";
      content = "google-site-verification=lZZtnaSx4HQ3MHXgAVydCGZNJOkqmEQYgKEJZrOIdTI";
      ttl = 1;
    };
    greencappuccino_net_root_txt_61751f = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "TXT";
      content = "MS=ms58679086";
      ttl = 1;
    };
    greencappuccino_net_root_txt_e31283 = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "TXT";
      content = "v=spf1 include:_spf.mx.cloudflare.net ~all";
      ttl = 1;
    };
    greencappuccino_net_llama_cname = {
      zone_id = zones."greencappuccino.net";
      name = "llama.greencappuccino.net";
      type = "CNAME";
      content = "baf2a39b-4c37-49f1-a128-45b1b9619c1e.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_openhands_cname = {
      zone_id = zones."greencappuccino.net";
      name = "openhands.greencappuccino.net";
      type = "CNAME";
      content = "baf2a39b-4c37-49f1-a128-45b1b9619c1e.cfargotunnel.com";
      ttl = 1;
      proxied = true;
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
    greencappuccino_net_stonecrop_cname = {
      zone_id = zones."greencappuccino.net";
      name = "stonecrop.greencappuccino.net";
      type = "CNAME";
      content = "4075d72c-94b0-41a7-8ce8-545d52fe0b02.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_superslicer_flatter_cname = {
      zone_id = zones."greencappuccino.net";
      name = "superslicer-flatter.greencappuccino.net";
      type = "CNAME";
      content = "greencappuccino.github.io";
      ttl = 1;
      proxied = false;
    };
    greencappuccino_net_vault_a = {
      zone_id = zones."greencappuccino.net";
      name = "vault.greencappuccino.net";
      type = "A";
      content = "150.230.165.183";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_vaxfinder_cname = {
      zone_id = zones."greencappuccino.net";
      name = "vaxfinder.greencappuccino.net";
      type = "CNAME";
      content = "vaxfinder.herokuapp.com";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_vllm_cname = {
      zone_id = zones."greencappuccino.net";
      name = "vllm.greencappuccino.net";
      type = "CNAME";
      content = "baf2a39b-4c37-49f1-a128-45b1b9619c1e.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_waybread_cname = {
      zone_id = zones."greencappuccino.net";
      name = "waybread.greencappuccino.net";
      type = "CNAME";
      content = "50019c80-b46f-426a-be8c-ce9456e72885.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    greencappuccino_net_www_cname = {
      zone_id = zones."greencappuccino.net";
      name = "www.greencappuccino.net";
      type = "CNAME";
      content = "brianlu.me";
      ttl = 1;
      proxied = true;
    };
  };
}
