# shamrock.systems -- 44 records.
#
# Transcribed from the live zone on 2026-09-17. Edit freely from
# here on: this file is the source of truth, not the dashboard.
let
  zones = import ../zones.nix;
in
{
  resource.cloudflare_dns_record = {
    shamrock_systems___dev_lan_a = {
      zone_id = zones."shamrock.systems";
      name = "*.dev.lan.shamrock.systems";
      type = "A";
      content = "127.0.0.1";
      ttl = 1;
    };
    shamrock_systems___cname = {
      zone_id = zones."shamrock.systems";
      name = "*.shamrock.systems";
      type = "CNAME";
      content = "k8s-proxy.shamrock.systems";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems__acme_challenge_gateway_istio_ingress_svc_lan_k8s_txt = {
      zone_id = zones."shamrock.systems";
      name = "_acme-challenge.gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
      type = "TXT";
      content = "w3XTj8mb3xbgyxXrk8mVOdcWDdRXnkI2fkGDlVSE_OY";
      ttl = 120;
    };
    shamrock_systems__acme_challenge_http_gateway_kube_system_svc_k8s_metal_lan_txt_1d8c66 = {
      zone_id = zones."shamrock.systems";
      name = "_acme-challenge.http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
      type = "TXT";
      content = "oy1Q28A7V1AoXUlCuek6uzvCIpGj5jqo4gOlFXuyQ4w";
      ttl = 120;
    };
    shamrock_systems__acme_challenge_http_gateway_kube_system_svc_k8s_metal_lan_txt_2f68f5 = {
      zone_id = zones."shamrock.systems";
      name = "_acme-challenge.http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
      type = "TXT";
      content = "V7UsuIOJ-l1RprTuAPrl-Ty9cUA9QX6Piyvzhvp3gto";
      ttl = 120;
    };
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
    shamrock_systems_auth_cname = {
      zone_id = zones."shamrock.systems";
      name = "auth.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_ceph_cname = {
      zone_id = zones."shamrock.systems";
      name = "ceph.shamrock.systems";
      type = "CNAME";
      content = "219b0bff-943e-4893-858d-c0b20a93f997.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_cf2024_1__domainkey_txt = {
      zone_id = zones."shamrock.systems";
      name = "cf2024-1._domainkey.shamrock.systems";
      type = "TXT";
      content = "\"v=DKIM1; h=sha256; k=rsa; p=MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAiweykoi+o48IOGuP7GR3X0MOExCUDY/BCRHoWBnh3rChl7WhdyCxW3jgq1daEjPPqoi7sJvdg5hEQVsgVRQP4DcnQDVjGMbASQtrY4WmB1VebF+RPJB2ECPsEDTpeiI5ZyUAwJaVX7r6bznU67g7LvFq35yIo4sdlmtZGV+i0H4cpYH9+3JJ78k\" \"m4KXwaf9xUJCWF6nxeD+qG6Fyruw1Qlbds2r85U9dkNDVAS3gioCvELryh1TxKGiVTkg4wqHTyHfWsp7KD3WQHYJn0RyfJJu6YEmL77zonn7p2SRMvTMP3ZEXibnC9gz3nnhR6wcYL8Q7zXypKTMD58bTixDSJwIDAQAB\"";
      ttl = 1;
    };
    shamrock_systems_dandelion0_metal_ssh_cname = {
      zone_id = zones."shamrock.systems";
      name = "dandelion0-metal-ssh.shamrock.systems";
      type = "CNAME";
      content = "baf2a39b-4c37-49f1-a128-45b1b9619c1e.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_dandelion0_metal_cname = {
      zone_id = zones."shamrock.systems";
      name = "dandelion0-metal.shamrock.systems";
      type = "CNAME";
      content = "baf2a39b-4c37-49f1-a128-45b1b9619c1e.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_em2895_cname = {
      zone_id = zones."shamrock.systems";
      name = "em2895.shamrock.systems";
      type = "CNAME";
      content = "u21509169.wl170.sendgrid.net";
      ttl = 1;
      proxied = false;
    };
    shamrock_systems_fs_cname = {
      zone_id = zones."shamrock.systems";
      name = "fs.shamrock.systems";
      type = "CNAME";
      content = "8db32a6f-bebb-4295-898b-509b5184c305.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_gateway_istio_ingress_svc_lan_k8s_cname = {
      zone_id = zones."shamrock.systems";
      name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
      type = "CNAME";
      content = "gateway.istio-ingress.svc.cluster.local";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_hubble_cname = {
      zone_id = zones."shamrock.systems";
      name = "hubble.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_k8s_api_cname = {
      zone_id = zones."shamrock.systems";
      name = "k8s-api.shamrock.systems";
      type = "CNAME";
      content = "1bbbcfd1-53f7-44db-ab07-2e5ff04684f4.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_k8s_metal_api_cname = {
      zone_id = zones."shamrock.systems";
      name = "k8s-metal-api.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_k8s_proxy_cname = {
      zone_id = zones."shamrock.systems";
      name = "k8s-proxy.shamrock.systems";
      type = "CNAME";
      content = "1bbbcfd1-53f7-44db-ab07-2e5ff04684f4.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_metal_cd_cname = {
      zone_id = zones."shamrock.systems";
      name = "metal-cd.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_metal_ceph_cname = {
      zone_id = zones."shamrock.systems";
      name = "metal-ceph.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_metal_grafana_cname = {
      zone_id = zones."shamrock.systems";
      name = "metal-grafana.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_metal_k8s_cname = {
      zone_id = zones."shamrock.systems";
      name = "metal-k8s.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_photos_cname = {
      zone_id = zones."shamrock.systems";
      name = "photos.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_pve_cname = {
      zone_id = zones."shamrock.systems";
      name = "pve.shamrock.systems";
      type = "CNAME";
      content = "f5e27f57-8aea-4558-8f05-316bcb05b058.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_r710a_metal_ssh_cname = {
      zone_id = zones."shamrock.systems";
      name = "r710a-metal-ssh.shamrock.systems";
      type = "CNAME";
      content = "f482247b-b5bf-4b42-b17f-fd023f466469.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_r710a_metal_cname = {
      zone_id = zones."shamrock.systems";
      name = "r710a-metal.shamrock.systems";
      type = "CNAME";
      content = "f482247b-b5bf-4b42-b17f-fd023f466469.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_r710b_metal_ssh_cname = {
      zone_id = zones."shamrock.systems";
      name = "r710b-metal-ssh.shamrock.systems";
      type = "CNAME";
      content = "0e86fbfe-d8bb-4649-8dee-b044fb08b599.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_r710b_metal_cname = {
      zone_id = zones."shamrock.systems";
      name = "r710b-metal.shamrock.systems";
      type = "CNAME";
      content = "0e86fbfe-d8bb-4649-8dee-b044fb08b599.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_router0_cname = {
      zone_id = zones."shamrock.systems";
      name = "router0.shamrock.systems";
      type = "CNAME";
      content = "20902525-a5d2-488b-a0c4-9968783d55f6.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_router1_cname = {
      zone_id = zones."shamrock.systems";
      name = "router1.shamrock.systems";
      type = "CNAME";
      content = "20902525-a5d2-488b-a0c4-9968783d55f6.cfargotunnel.com";
      ttl = 1;
      proxied = true;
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
    shamrock_systems_s3_metal_cname = {
      zone_id = zones."shamrock.systems";
      name = "s3-metal.shamrock.systems";
      type = "CNAME";
      content = "17795c22-20bb-4622-bf10-5fafc3f2dc78.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_s3_cname = {
      zone_id = zones."shamrock.systems";
      name = "s3.shamrock.systems";
      type = "CNAME";
      content = "c2cc8493-abcf-4cee-b690-fa11e6009b57.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_root_cname = {
      zone_id = zones."shamrock.systems";
      name = "shamrock.systems";
      type = "CNAME";
      content = "1bbbcfd1-53f7-44db-ab07-2e5ff04684f4.cfargotunnel.com";
      ttl = 1;
      proxied = true;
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
    shamrock_systems_status_cname = {
      zone_id = zones."shamrock.systems";
      name = "status.shamrock.systems";
      type = "CNAME";
      content = "shamrock.freshstatus.io";
      ttl = 1;
      proxied = true;
    };
    shamrock_systems_wac_lan_a = {
      zone_id = zones."shamrock.systems";
      name = "wac.lan.shamrock.systems";
      type = "A";
      content = "10.76.20.20";
      ttl = 1;
    };
    shamrock_systems_workstation_tmp_cname = {
      zone_id = zones."shamrock.systems";
      name = "workstation-tmp.shamrock.systems";
      type = "CNAME";
      content = "145d54e2-ee35-4cf4-ba96-dbfc9faeb83c.cfargotunnel.com";
      ttl = 1;
      proxied = true;
    };
  };
}
