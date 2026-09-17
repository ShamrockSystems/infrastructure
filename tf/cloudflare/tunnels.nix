# Cloudflare Tunnels -- adopted 2026-09-17.
#
# All 18 existed before this repo did; every one is remotely configured
# (config_src = "cloudflare") and none were healthy at adoption -- they are
# recorded here as a faithful snapshot, not because they carry traffic.
#
# tunnel_secret is deliberately absent. Cloudflare will not return it, and
# writing a fresh one would break any connector still pointed at the tunnel.
let
  account = import ./account.nix;
in
{
  resource.cloudflare_zero_trust_tunnel_cloudflared = {
    tunnel_dandelion0 = {
      account_id = account;
      config_src = "cloudflare";
      name = "dandelion0";
    };
    tunnel_high_oak_robotics_printer_sidewinder = {
      account_id = account;
      config_src = "cloudflare";
      name = "High Oak Robotics Printer Sidewinder";
    };
    tunnel_r710a_metal_lan_shamrock_systems = {
      account_id = account;
      config_src = "cloudflare";
      name = "r710a.metal.lan.shamrock.systems";
    };
    tunnel_r710b_metal_lan_shamrock_systems = {
      account_id = account;
      config_src = "cloudflare";
      name = "r710b.metal.lan.shamrock.systems";
    };
    tunnel_r710c_metal_lan_shamrock_systems = {
      account_id = account;
      config_src = "cloudflare";
      name = "r710c.metal.lan.shamrock.systems";
    };
    tunnel_ryntemp = {
      account_id = account;
      config_src = "cloudflare";
      name = "ryntemp";
    };
    tunnel_shamrock_adfs = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-adfs";
    };
    tunnel_shamrock_ceph = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-ceph";
    };
    tunnel_shamrock_k8s = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-k8s";
    };
    tunnel_shamrock_metal_k8s = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-metal-k8s";
    };
    tunnel_shamrock_pve = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-pve";
    };
    tunnel_shamrock_router = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-router";
    };
    tunnel_shamrock_s3 = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-s3";
    };
    tunnel_shamrock_ssh_kubem = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-ssh-kubem";
    };
    tunnel_shamrock_wac = {
      account_id = account;
      config_src = "cloudflare";
      name = "shamrock-wac";
    };
    tunnel_stonecrop = {
      account_id = account;
      config_src = "cloudflare";
      name = "stonecrop";
    };
    tunnel_waybread = {
      account_id = account;
      config_src = "cloudflare";
      name = "waybread";
    };
    tunnel_workstation = {
      account_id = account;
      config_src = "cloudflare";
      name = "workstation";
    };
  };
  resource.cloudflare_zero_trust_tunnel_cloudflared_config = {
    tunnel_dandelion0 = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "dandelion0-metal-ssh.shamrock.systems";
            origin_request = { };
            service = "ssh://localhost";
          }
          {
            hostname = "dandelion0-metal.shamrock.systems";
            origin_request = {
              ca_pool = "/certificates/0-self-signed-ca.pem";
            };
            service = "https://localhost:9090";
          }
          {
            hostname = "openhands.greencappuccino.net";
            origin_request = { };
            service = "http://localhost:3000";
          }
          {
            hostname = "llama.greencappuccino.net";
            origin_request = { };
            service = "http://localhost:8080";
          }
          {
            hostname = "vllm.greencappuccino.net";
            origin_request = { };
            service = "http://localhost:8000";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "baf2a39b-4c37-49f1-a128-45b1b9619c1e";
    };
    tunnel_high_oak_robotics_printer_sidewinder = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "printer-sidewinder.highoakrobotics.com";
            origin_request = {
              no_tls_verify = true;
            };
            service = "https://localhost";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "d23ba1d1-5dfe-48dc-8d78-4e0e07abd8df";
    };
    tunnel_r710a_metal_lan_shamrock_systems = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "r710a-metal.shamrock.systems";
            origin_request = {
              ca_pool = "/certificates/0-self-signed-ca.pem";
              http2_origin = true;
              http_host_header = "";
              origin_server_name = "";
            };
            service = "https://localhost:9090";
          }
          {
            hostname = "r710a-metal-ssh.shamrock.systems";
            origin_request = { };
            service = "ssh://localhost";
          }
          {
            service = "http_status:503";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "f482247b-b5bf-4b42-b17f-fd023f466469";
    };
    tunnel_r710b_metal_lan_shamrock_systems = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "r710b-metal.shamrock.systems";
            origin_request = {
              ca_pool = "/certificates/0-self-signed-ca.pem";
              http2_origin = true;
            };
            service = "https://localhost:9090";
          }
          {
            hostname = "r710b-metal-ssh.shamrock.systems";
            origin_request = { };
            service = "ssh://localhost";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "0e86fbfe-d8bb-4649-8dee-b044fb08b599";
    };
    tunnel_shamrock_adfs = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "fs.shamrock.systems";
            origin_request = {
              http_host_header = "fs.shamrock.systems";
              no_tls_verify = true;
              origin_server_name = "fs.shamrock.systems";
            };
            service = "https://localhost";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "8db32a6f-bebb-4295-898b-509b5184c305";
    };
    tunnel_shamrock_ceph = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "ceph.shamrock.systems";
            origin_request = { };
            service = "https://ceph.shamrock.systems";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "219b0bff-943e-4893-858d-c0b20a93f997";
    };
    tunnel_shamrock_k8s = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "k8s-api.shamrock.systems";
            origin_request = {
              no_tls_verify = true;
              proxy_type = "socks";
            };
            service = "https://10.76.30.12:6443";
          }
          {
            hostname = "shamrock.systems";
            origin_request = {
              origin_server_name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
            };
            service = "https://gateway.istio-ingress.svc.cluster.local";
          }
          {
            hostname = "*.shamrock.systems";
            origin_request = {
              no_tls_verify = true;
              origin_server_name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
            };
            service = "https://gateway.istio-ingress.svc.cluster.local";
          }
          {
            hostname = "*.srock.cc";
            origin_request = {
              origin_server_name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
            };
            service = "https://gateway.istio-ingress.svc.cluster.local";
          }
          {
            hostname = "*.torad.cc";
            origin_request = {
              origin_server_name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
            };
            service = "https://gateway.istio-ingress.svc.cluster.local";
          }
          {
            hostname = "*.noodlecases.tech";
            origin_request = {
              origin_server_name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
            };
            service = "https://gateway.istio-ingress.svc.cluster.local";
          }
          {
            hostname = "codestrands.tech";
            origin_request = {
              origin_server_name = "gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
            };
            service = "https://gateway.istio-ingress.svc.cluster.local";
          }
          {
            service = "https://gateway.istio-ingress.svc.lan.k8s.shamrock.systems";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "1bbbcfd1-53f7-44db-ab07-2e5ff04684f4";
    };
    tunnel_shamrock_metal_k8s = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "k8s-metal-api.shamrock.systems";
            origin_request = {
              no_tls_verify = true;
            };
            service = "https://kubernetes.default.svc:443";
          }
          {
            hostname = "metal-cd.shamrock.systems";
            origin_request = {
              no_tls_verify = false;
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "metal-ceph.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "s3-metal.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "*.forging.cc";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "metal-k8s.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "metal-grafana.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "auth.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "photos.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            hostname = "hubble.shamrock.systems";
            origin_request = {
              origin_server_name = "http-gateway.kube-system.svc.k8s.metal.lan.shamrock.systems";
            };
            service = "https://cilium-gateway-http-gateway.kube-system.svc";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "17795c22-20bb-4622-bf10-5fafc3f2dc78";
    };
    tunnel_shamrock_pve = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "pve.shamrock.systems";
            origin_request = {
              no_tls_verify = false;
              origin_server_name = "pve.shamrock.systems";
            };
            service = "https://pve.shamrock.systems";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "f5e27f57-8aea-4558-8f05-316bcb05b058";
    };
    tunnel_shamrock_router = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "router0.shamrock.systems";
            origin_request = {
              http_host_header = "router0.lan.shamrock.systems";
              no_tls_verify = true;
            };
            service = "https://10.76.10.2";
          }
          {
            hostname = "router1.shamrock.systems";
            origin_request = {
              http_host_header = "router1.lan.shamrock.systems";
              no_tls_verify = true;
            };
            service = "https://10.76.10.3";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "20902525-a5d2-488b-a0c4-9968783d55f6";
    };
    tunnel_shamrock_s3 = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "s3.shamrock.systems";
            origin_request = {
              no_tls_verify = false;
              origin_server_name = "s3.shamrock.systems";
            };
            service = "https://s3.shamrock.systems";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "c2cc8493-abcf-4cee-b690-fa11e6009b57";
    };
    tunnel_shamrock_ssh_kubem = {
      account_id = account;
      config = {
        ingress = [
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "a27c1fab-03b6-449b-90ec-086d0037c0c4";
    };
    tunnel_shamrock_wac = {
      account_id = account;
      config = {
        ingress = [
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "a76eec59-bf5e-4408-8a91-d2b9c548b490";
    };
    tunnel_stonecrop = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "stonecrop.greencappuccino.net";
            origin_request = {
              no_tls_verify = true;
            };
            service = "https://localhost";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "4075d72c-94b0-41a7-8ce8-545d52fe0b02";
    };
    tunnel_waybread = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "waybread.greencappuccino.net";
            origin_request = { };
            service = "ssh://127.0.0.1:22";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "50019c80-b46f-426a-be8c-ce9456e72885";
    };
    tunnel_workstation = {
      account_id = account;
      config = {
        ingress = [
          {
            hostname = "workstation-tmp.shamrock.systems";
            origin_request = { };
            service = "ssh://localhost:22";
          }
          {
            service = "http_status:404";
          }
        ];
      };
      source = "cloudflare";
      tunnel_id = "145d54e2-ee35-4cf4-ba96-dbfc9faeb83c";
    };
  };
}
