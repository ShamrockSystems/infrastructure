# mTLS in front of Home Assistant: who may present a certificate, which
# hostname demands one, and the rule that turns "demands" into enforcement.
#
# Steps 7 and 9 of the client-certificate guide are both here. The guide walks
# them through the dashboard because it assumes issuance is manual; it does not
# have to be. What stays manual is only the part that must: the private key,
# which is generated on the workstation by `just mtls-key <device>` and never
# goes anywhere near Cloudflare or this repository.
#
# A CSR is a public request and is committed under mtls/csr/. The certificate
# Cloudflare signs is public too, and comes back through OpenTofu state, which
# is where `just mtls-p12 <device>` reads it from.
#
# Adding a device is therefore: run mtls-key, commit the CSR, apply, run
# mtls-p12. The list below is derived from the directory, so the only edit is
# the CSR file appearing.
let
  zones = import ./zones.nix;

  zone = zones."greencappuccino.net";
  protectedHost = "ha.greencappuccino.net";

  csrDir = ./../../mtls/csr;

  devices =
    if builtins.pathExists csrDir then
      builtins.filter (f: builtins.match ".*\\.csr" f != null) (builtins.attrNames (builtins.readDir csrDir))
    else
      [ ];

  nameOf = f: builtins.replaceStrings [ ".csr" ] [ "" ] f;

  # Matches key_of() in mtls/client-cert.nix -- the script finds the issued
  # certificate in state by this name, so the two must not drift.
  keyOf =
    d:
    "client_cert_" + builtins.replaceStrings [ "-" "." ] [ "_" "_" ] d;
in
{
  # One certificate per device, signed by Cloudflare's managed CA from the CSR
  # we generated. Cloudflare never sees the private key.
  resource.cloudflare_client_certificate = builtins.listToAttrs (
    map (f: {
      name = keyOf (nameOf f);
      value = {
        zone_id = zone;
        csr = builtins.readFile (csrDir + "/${f}");
        # Long enough that rotation is a deliberate act rather than a recurring
        # chore, short enough that a lost device is not permanent.
        validity_days = 365;
      };
    }) devices
  );

  # The "Hosts" list in SSL/TLS -> Client Certificates: the hostnames on which
  # Cloudflare will actually ask for a client certificate. Without this, an
  # issued certificate is never requested during the handshake, so
  # cf.tls_client_auth.cert_verified is false for everyone and the rule below
  # blocks all traffic -- which is exactly what happened before this was added.
  #
  # Zone-level singleton: the list is the complete set for the zone, and the
  # import id is just the zone id. A second mTLS hostname is another entry
  # here, not another resource.
  #
  # mtls_certificate_id is omitted deliberately -- that selects an uploaded
  # custom CA, and these certificates come from the Cloudflare managed CA.
  resource.cloudflare_certificate_authorities_hostname_associations.greencappuccino_net = {
    zone_id = zone;
    hostnames = [ protectedHost ];
  };

  # A different setting, despite the similar name: this forwards the verified
  # client certificate to the origin in request headers. It does not cause one
  # to be requested -- the association above does that.
  resource.cloudflare_zero_trust_access_mtls_hostname_settings.greencappuccino_net = {
    zone_id = zone;
    settings = [
      {
        hostname = protectedHost;
        client_certificate_forwarding = true;
        china_network = false;
      }
    ];
  };

  # Enforcement. Without this the hostname merely offers mTLS.
  #
  # The revocation test is not redundant with cert_verified: Cloudflare
  # documents that cert_verified can stay true for a revoked certificate from
  # its managed CA, so revoking a lost device would otherwise do nothing.
  #
  # No path is excluded, deliberately. Carving out /api/webhook/ is a common
  # suggestion and a bad one -- a Home Assistant webhook id is itself the
  # credential, and an exception would expose every webhook on the instance to
  # anyone who guesses one.
  #
  # This is the zone's single http_request_firewall_custom entrypoint: further
  # rules for this zone append to the list below rather than declaring another
  # resource. The Free plan allows five.
  resource.cloudflare_ruleset.greencappuccino_net_firewall = {
    zone_id = zone;
    name = "custom firewall";
    kind = "zone";
    phase = "http_request_firewall_custom";
    rules = [
      {
        description = "Require mTLS for Home Assistant";
        expression = "(not cf.tls_client_auth.cert_verified or cf.tls_client_auth.cert_revoked) and (http.host eq \"${protectedHost}\")";
        action = "block";
        enabled = true;
      }
    ];
  };
}
