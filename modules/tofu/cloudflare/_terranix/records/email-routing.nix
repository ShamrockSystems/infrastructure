# Cloudflare Email Routing, across every zone that receives mail.
#
# Three zones forward mail through Cloudflare: brianlu.me, greencappuccino.net
# and shamrock.systems. Each needs the same four things -- the MX set Cloudflare
# assigns, an SPF record naming Cloudflare as a permitted sender, Cloudflare's
# DKIM key, and a DMARC policy.
#
# The MX hostnames differ per zone because Cloudflare assigns them per zone;
# they are not interchangeable. brianlu.me got the numbered route* set, the
# other two got named servers.
#
# DMARC is p=none on both zones that have it -- reporting only, no enforcement.
# Tightening that to quarantine or reject is a deliberate future step, and worth
# doing only once the aggregate reports say nothing legitimate would be caught.
let
  zones = import ../../_zones.nix;
in
{
  resource.cloudflare_dns_record = {
    brianlu_me_mx_route3 = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "MX";
      content = "route3.mx.cloudflare.net";
      ttl = 1;
      priority = 63;
    };
    brianlu_me_mx_route1 = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "MX";
      content = "route1.mx.cloudflare.net";
      ttl = 1;
      priority = 63;
    };
    brianlu_me_mx_route2 = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "MX";
      content = "route2.mx.cloudflare.net";
      ttl = 1;
      priority = 79;
    };
    brianlu_me_spf = {
      zone_id = zones."brianlu.me";
      name = "brianlu.me";
      type = "TXT";
      content = "v=spf1 include:_spf.mx.cloudflare.net ~all";
      ttl = 1;
    };
    brianlu_me_dkim_cf2024 = {
      zone_id = zones."brianlu.me";
      name = "cf2024-1._domainkey.brianlu.me";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
    };
    greencappuccino_net_dmarc = {
      zone_id = zones."greencappuccino.net";
      name = "_dmarc.greencappuccino.net";
      type = "TXT";
      content = "v=DMARC1; p=none; rua=mailto:me@greencappuccino.net";
      ttl = 1;
    };
    greencappuccino_net_dkim_cf2024 = {
      zone_id = zones."greencappuccino.net";
      name = "cf2024-1._domainkey.greencappuccino.net";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
    };
    greencappuccino_net_mx_amir = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "MX";
      content = "amir.mx.cloudflare.net";
      ttl = 1;
      priority = 69;
    };
    greencappuccino_net_mx_isaac = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "MX";
      content = "isaac.mx.cloudflare.net";
      ttl = 1;
      priority = 71;
    };
    greencappuccino_net_mx_linda = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "MX";
      content = "linda.mx.cloudflare.net";
      ttl = 1;
      priority = 9;
    };
    greencappuccino_net_spf = {
      zone_id = zones."greencappuccino.net";
      name = "greencappuccino.net";
      type = "TXT";
      content = "v=spf1 include:_spf.mx.cloudflare.net ~all";
      ttl = 1;
    };
    shamrock_systems_dmarc = {
      zone_id = zones."shamrock.systems";
      name = "_dmarc.shamrock.systems";
      type = "TXT";
      content = "v=DMARC1; p=none; rua=mailto:admin@shamrock.systems";
      ttl = 1;
    };
    shamrock_systems_dkim_cf2024 = {
      zone_id = zones."shamrock.systems";
      name = "cf2024-1._domainkey.shamrock.systems";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
    };
    shamrock_systems_mx_linda = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "MX";
      content = "linda.mx.cloudflare.net";
      ttl = 1;
      priority = 78;
    };
    shamrock_systems_mx_isaac = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "MX";
      content = "isaac.mx.cloudflare.net";
      ttl = 1;
      priority = 89;
    };
    shamrock_systems_mx_amir = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "MX";
      content = "amir.mx.cloudflare.net";
      ttl = 1;
      priority = 4;
    };
    shamrock_systems_spf = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "TXT";
      content = "v=spf1 include:_spf.mx.cloudflare.net ~all";
      ttl = 1;
    };
  };
}
