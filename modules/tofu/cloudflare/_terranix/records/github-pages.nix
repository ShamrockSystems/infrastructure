# GitHub Pages.
#
# Four sites, one per zone, plus the verification records GitHub requires to
# prove domain ownership before it will serve a custom domain.
#
#   brianlu.me            -> greencappuccino.github.io
#   greencappuccino.net   -> brianlu.me   (the same site, one hop further)
#   forging.cc            -> greencappuccino.github.io
#   highoakrobotics.com   -> highoakrobotics.github.io
#
# The _github-pages-challenge-* records are per-account, not per-site: the label
# carries the GitHub username that verified the domain. _github-challenge-
# shamrockteam is the organisation-level equivalent for shamrock.systems.
#
# None of these are proxied. GitHub Pages terminates TLS itself and an orange
# cloud in front of it breaks certificate issuance.
let
  zones = import ../../_zones.nix;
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
    brianlu_me_www_cname = {
      zone_id = zones."brianlu.me";
      name = "www.brianlu.me";
      type = "CNAME";
      content = "greencappuccino.github.io";
      ttl = 1;
      proxied = false;
    };
    forging_cc__github_pages_challenge_greencappuccino = {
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
    forging_cc_www_cname = {
      zone_id = zones."forging.cc";
      name = "www.forging.cc";
      type = "CNAME";
      content = "forging.cc";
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
    greencappuccino_net_superslicer_flatter_cname = {
      zone_id = zones."greencappuccino.net";
      name = "superslicer-flatter.greencappuccino.net";
      type = "CNAME";
      content = "greencappuccino.github.io";
      ttl = 1;
      proxied = false;
    };
    greencappuccino_net_www_cname = {
      zone_id = zones."greencappuccino.net";
      name = "www.greencappuccino.net";
      type = "CNAME";
      content = "brianlu.me";
      ttl = 1;
      proxied = true;
    };
    highoakrobotics_com___cname = {
      zone_id = zones."highoakrobotics.com";
      name = "*.highoakrobotics.com";
      type = "CNAME";
      content = "highoakrobotics.com";
      ttl = 1;
      proxied = false;
    };
    highoakrobotics_com__github_pages_challenge_highoakrobotics = {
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
    highoakrobotics_com_www_cname = {
      zone_id = zones."highoakrobotics.com";
      name = "www.highoakrobotics.com";
      type = "CNAME";
      content = "highoakrobotics.com";
      ttl = 1;
      proxied = false;
    };
    shamrock_systems__github_challenge_shamrockteam = {
      zone_id = zones."shamrock.systems";
      name = "_github-challenge-shamrockteam.shamrock.systems";
      type = "TXT";
      content = "4f85dd794b";
      ttl = 1;
    };
  };
}
