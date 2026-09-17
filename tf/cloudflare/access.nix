# Zero Trust Access -- adopted 2026-09-17.
#
# 20 applications and the 2 reusable policies they share.
#
# The three identity providers (onetimepin, Azure AD, GitHub) are NOT managed
# here: Cloudflare redacts their OAuth client_secret, so adopting them would
# mean inventing a secret and writing it into plaintext state. Apps reference
# them by UUID in allowed_idps, which is public.
let
  account = import ./account.nix;
in
{
  resource.cloudflare_zero_trust_access_application = {
    app_ai = {
      account_id = account;
      allowed_idps = [
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "openhands.greencappuccino.net";
        }
        {
          type = "public";
          uri = "llama.greencappuccino.net";
        }
        {
          type = "public";
          uri = "vllm.greencappuccino.net";
        }
      ];
      domain = "openhands.greencappuccino.net";
      enable_binding_cookie = false;
      http_only_cookie_attribute = false;
      name = "AI";
      options_preflight_bypass = false;
      policies = [
        {
          id = "eb9a5db6-f084-4fd6-a989-a9b95a46280e";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_alertmanager = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "alertmanager.shamrock.systems";
        }
      ];
      domain = "alertmanager.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "Alertmanager";
      options_preflight_bypass = false;
      policies = [
        {
          id = "8e6191b7-b59c-40b4-8283-236e62ebf623";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_app_launcher = {
      account_id = account;
      # Spelled out because the provider defaults it. Cloudflare already shows
      # "Welcome!" on the launcher page -- the API just reports the design as {}
      # until something writes it -- so declaring it matches what is rendered
      # today and stops the attribute diffing on every plan.
      landing_page_design = {
        title = "Welcome!";
      };
      auto_redirect_to_identity = false;
      domain = "shamrock.cloudflareaccess.com";
      name = "App Launcher";
      policies = [
        {
          id = "44e36b6d-21de-480f-838f-5daf86f6e0e8";
          precedence = 2;
        }
      ];
      session_duration = "24h";
      skip_app_launcher_login_page = false;
      type = "app_launcher";
    };
    app_ceph = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "ceph.shamrock.systems";
        }
      ];
      domain = "ceph.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/Ceph.png";
      name = "Ceph";
      options_preflight_bypass = false;
      policies = [
        {
          id = "3997f5bc-79ed-4b9d-a562-f9f6bc34447b";
          precedence = 2;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_ceph_acme = {
      account_id = account;
      app_launcher_visible = false;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "ceph.shamrock.systems/.well-known/acme-challenge";
        }
      ];
      domain = "ceph.shamrock.systems/.well-known/acme-challenge";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "Ceph ACME";
      options_preflight_bypass = false;
      policies = [
        {
          id = "221356d2-e629-44d9-818a-45eab00ebbf2";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_high_oak_robotics_printer_sidewinder = {
      account_id = account;
      allowed_idps = [
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "printer-sidewinder.highoakrobotics.com";
        }
      ];
      domain = "printer-sidewinder.highoakrobotics.com";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/Octoprint.png";
      name = "High Oak Robotics Printer Sidewinder";
      options_preflight_bypass = false;
      policies = [
        {
          id = "bdd9f5f0-9dea-473d-9f17-b5519b02aa08";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_metal = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      app_launcher_visible = false;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "r710*-metal.shamrock.systems";
        }
        {
          type = "public";
          uri = "metal-ceph.shamrock.systems";
        }
        {
          type = "public";
          uri = "metal-cd.shamrock.systems";
        }
      ];
      domain = "r710*-metal.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "metal";
      options_preflight_bypass = false;
      policies = [
        {
          id = "0c6ecbdc-c4d1-47bf-bd9e-c1d6e53fb5f6";
          precedence = 1;
        }
        {
          id = "eb9a5db6-f084-4fd6-a989-a9b95a46280e";
          precedence = 2;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_metal_ssh = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "*-metal-ssh.shamrock.systems";
        }
      ];
      domain = "*-metal-ssh.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "metal SSH";
      options_preflight_bypass = false;
      policies = [
        {
          id = "d7940c53-0930-494b-b29e-9ddfae664e89";
          precedence = 1;
        }
        {
          id = "eb9a5db6-f084-4fd6-a989-a9b95a46280e";
          precedence = 2;
        }
      ];
      service_auth_401_redirect = true;
      session_duration = "24h";
      skip_interstitial = true;
      type = "self_hosted";
    };
    app_prometheus = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "prometheus.shamrock.systems";
        }
      ];
      domain = "prometheus.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "Prometheus";
      options_preflight_bypass = false;
      policies = [
        {
          id = "6ad98c4e-94b7-44aa-ad63-81c0dde7f024";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_proxmox = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "pve.shamrock.systems";
        }
      ];
      domain = "pve.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/Proxmox.png";
      name = "Proxmox";
      options_preflight_bypass = false;
      policies = [
        {
          id = "71ae5f29-1acc-4c6b-886a-3db20416d913";
          precedence = 2;
        }
        {
          id = "f4e58afb-aeae-4e94-83ed-6a5ea1474e51";
          precedence = 3;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_proxmox_acme = {
      account_id = account;
      app_launcher_visible = false;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "pve.shamrock.systems/.well-known/acme-challenge";
        }
      ];
      domain = "pve.shamrock.systems/.well-known/acme-challenge";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "Proxmox ACME";
      options_preflight_bypass = false;
      policies = [
        {
          id = "b81876a9-8298-4cb1-8dbb-3285652f93ef";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_router0 = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "router0.shamrock.systems";
        }
      ];
      domain = "router0.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/OPNsense.png";
      name = "router0";
      options_preflight_bypass = false;
      policies = [
        {
          id = "77c8911c-faa1-4112-94eb-5ec448e2d20b";
          precedence = 2;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_router1 = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "router1.shamrock.systems";
        }
      ];
      domain = "router1.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/OPNsense.png";
      name = "router1";
      options_preflight_bypass = false;
      policies = [
        {
          id = "139ea021-4d60-419e-b529-a63f1fbbff09";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_ssh = {
      account_id = account;
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "*.ssh.shamrock.systems";
        }
      ];
      domain = "*.ssh.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "SSH";
      options_preflight_bypass = false;
      policies = [
        {
          id = "e1bfddfc-0183-4663-8938-2d70768f37a7";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_stonecrop = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "stonecrop.greencappuccino.net";
        }
      ];
      domain = "stonecrop.greencappuccino.net";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/Octoprint.png";
      name = "Stonecrop";
      options_preflight_bypass = false;
      policies = [
        {
          id = "c317667c-3d61-415a-98f8-67e9a8d033a9";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_vaultwarden_admin = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "vault.greencappuccino.net/admin";
        }
      ];
      domain = "vault.greencappuccino.net/admin";
      enable_binding_cookie = false;
      http_only_cookie_attribute = false;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/Vaultwarden.png";
      name = "Vaultwarden Admin";
      options_preflight_bypass = false;
      policies = [
        {
          id = "7ca14f17-cf24-4ed6-aa9c-8ca85e8976a7";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_warp_login_app = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
        "baf99378-7db6-491a-a382-bb1d7482446c"
      ];
      auto_redirect_to_identity = false;
      domain = "shamrock.cloudflareaccess.com/warp";
      name = "Warp Login App";
      policies = [
        {
          id = "c32c6424-ba3a-4419-af19-23b4f5518651";
          precedence = 1;
        }
        {
          id = "eb9a5db6-f084-4fd6-a989-a9b95a46280e";
          precedence = 2;
        }
      ];
      session_duration = "24h";
      type = "warp";
    };
    app_waybread_ssh = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "waybread.greencappuccino.net";
        }
      ];
      domain = "waybread.greencappuccino.net";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "waybread SSH";
      options_preflight_bypass = false;
      policies = [
        {
          id = "02d507e0-1509-4d4e-adf5-a304e34654f0";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      skip_interstitial = true;
      type = "ssh";
    };
    app_windows_admin_center = {
      account_id = account;
      allowed_idps = [
        "6fad94d2-e6b0-4b36-96bf-687304b77093"
      ];
      app_launcher_visible = true;
      auto_redirect_to_identity = true;
      destinations = [
        {
          type = "public";
          uri = "wac.lan.shamrock.systems";
        }
      ];
      domain = "wac.lan.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      logo_url = "https://s3.shamrock.systems/shamrock-static-assets/access-launcher/WAC.png";
      name = "Windows Admin Center";
      options_preflight_bypass = false;
      policies = [
        {
          id = "84d74ec2-17cd-48b6-937e-fd7216997d68";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
    app_workstation_tmp_ssh = {
      account_id = account;
      app_launcher_visible = true;
      auto_redirect_to_identity = false;
      destinations = [
        {
          type = "public";
          uri = "workstation-tmp.shamrock.systems";
        }
      ];
      domain = "workstation-tmp.shamrock.systems";
      enable_binding_cookie = false;
      http_only_cookie_attribute = true;
      name = "workstation tmp SSH";
      options_preflight_bypass = false;
      policies = [
        {
          id = "421db8ea-9945-4513-bbc8-69d2fd8ed5ac";
          precedence = 1;
        }
      ];
      session_duration = "24h";
      type = "self_hosted";
    };
  };
  resource.cloudflare_zero_trust_access_policy = {
    admin_ad = {
      account_id = account;
      decision = "allow";
      include = [
        {
          azure_ad = {
            id = "9811ffe4-a112-4b3e-b7de-7c6a235b1351";
            identity_provider_id = "6fad94d2-e6b0-4b36-96bf-687304b77093";
          };
        }
      ];
      name = "Admin AD";
      session_duration = "24h";
    };
    github = {
      account_id = account;
      decision = "allow";
      include = [
        {
          email = {
            email = "me@greencappuccino.net";
          };
        }
      ];
      name = "Github";
      session_duration = "24h";
    };
  };
}
