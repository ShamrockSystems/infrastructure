# WAF and mTLS -- capability, not content.
#
# There is nothing to adopt. A sweep of all nine zones found only three
# user-owned rulesets (dynamic redirects on greencappuccino.net, header
# transforms and config settings on shamrock.systems) and all three are empty.
# The other rulesets Cloudflare reports are kind = "managed" -- its own
# Normalization, Free Managed and DDoS L7 rulesets, which are not manageable as
# cloudflare_ruleset resources.
#
# Know the ceiling before writing rules here: every zone is on the Free plan,
# which allows 5 custom rules per zone, no regex matching, and none of the
# Cloudflare Managed or OWASP rulesets (Pro and above). The token now carries
# Zone > Zone WAF > Edit, so the API side is ready whenever a rule is.
# Cache Rules (the http_request_cache_settings phase) are a separate
# permission, Zone > Cache Rules > Edit: without it the API answers 403
# "request is not authorized" (2026-12-03, rook-ceph-public's cache rule).
#
# A custom rule, when one is wanted:
#
#   resource.cloudflare_ruleset.shamrock_waf = {
#     zone_id = zones."shamrock.systems";
#     name = "custom firewall";
#     kind = "zone";
#     phase = "http_request_firewall_custom";
#     rules = [
#       {
#         action = "block";
#         expression = "(http.request.uri.path contains \"/admin\" and ip.src ne 203.0.113.1)";
#         description = "admin from anywhere but home";
#         enabled = true;
#       }
#     ];
#   };
#
# For the client certificates you have in mind, the resources are
# cloudflare_zero_trust_access_mtls_certificate (upload the CA, associate it
# with hostnames) and cloudflare_zero_trust_access_mtls_hostname_settings
# (turn client-cert forwarding on per hostname). Account > Access: Mutual TLS
# Certificates > Edit is already on the token. Note the CA certificate is public
# material -- the private key never goes to Cloudflare -- so that one can live
# in the repo rather than in sops.
{ }
