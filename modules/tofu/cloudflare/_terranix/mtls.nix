# mTLS in front of the Home Assistants: who may present a certificate, which
# hostnames demand one, and the rule that turns "demands" into enforcement.
#
# Steps 7 and 9 of the client-certificate guide are both here. The guide walks
# them through the dashboard because it assumes issuance is manual; it does not
# have to be. What stays manual is only the part that must: the private key,
# which is generated on the workstation by `just mtls key <device> <zone>` and
# never goes anywhere near Cloudflare or this repository.
#
# A CSR is a public request and is committed under ../mtls/csr/<zone>/. The
# certificate Cloudflare signs is public too, and comes back through OpenTofu
# state, which is where `just mtls p12 <device>` reads it from.
#
# Everything is per zone, because Cloudflare's managed CA is: a certificate
# issued on one zone is not accepted on another. So a device belongs to the
# zone its CSR sits under, and protecting a hostname in a new zone is an entry
# in protectedHosts plus a directory of CSRs.
#
# Adding a device is therefore: run `mtls key`, commit the CSR, apply, run
# `mtls p12`. The certificates below are derived from the directories, so the
# only edit is the CSR file appearing.
let
  zones = import ../_zones.nix;

  # Zone -> the hostnames in it that require a client certificate.
  protectedHosts = {
    "greencappuccino.net" = [ "ha.greencappuccino.net" ];
    "kerria.dev" = [ "ha.kerria.dev" ];
  };

  csrRoot = ../mtls/csr;

  csrsIn =
    zone:
    let
      dir = csrRoot + "/${zone}";
    in
    if builtins.pathExists dir then
      map (f: dir + "/${f}") (
        builtins.filter (f: builtins.match ".*\\.csr" f != null) (builtins.attrNames (builtins.readDir dir))
      )
    else
      [ ];

  nameOf = p: builtins.replaceStrings [ ".csr" ] [ "" ] (baseNameOf p);

  # Matches key_of() in mtls/client-cert.nix -- the script finds the issued
  # certificate in state by this name, so the two must not drift. The zone is
  # deliberately not part of it: device names are already unique across zones
  # (the keys sit side by side in one directory), and leaving it out keeps the
  # certificates issued before there was a second zone at their addresses.
  keyOf = d: "client_cert_" + builtins.replaceStrings [ "-" "." ] [ "_" "_" ] d;

  zoneKey = zone: builtins.replaceStrings [ "." ] [ "_" ] zone;

  # `eq` for a lone host keeps the expression Cloudflare already holds for
  # greencappuccino.net unchanged; `in` once a zone has more than one.
  hostMatch =
    hosts:
    if builtins.length hosts == 1 then
      "http.host eq \"${builtins.head hosts}\""
    else
      "http.host in {${builtins.concatStringsSep " " (map (h: "\"${h}\"") hosts)}}";

  perZone =
    f:
    builtins.listToAttrs (
      map (zone: {
        name = zoneKey zone;
        value = f zone protectedHosts.${zone};
      }) (builtins.attrNames protectedHosts)
    );
in
{
  # One certificate per device, signed by Cloudflare's managed CA from the CSR
  # we generated. Cloudflare never sees the private key.
  resource.cloudflare_client_certificate = builtins.listToAttrs (
    builtins.concatMap (
      zone:
      map (csr: {
        name = keyOf (nameOf csr);
        value = {
          zone_id = zones.${zone};
          csr = builtins.readFile csr;
          # Long enough that rotation is a deliberate act rather than a
          # recurring chore, short enough that a lost device is not permanent.
          validity_days = 365;
        };
      }) (csrsIn zone)
    ) (builtins.attrNames protectedHosts)
  );

  # The "Hosts" list in SSL/TLS -> Client Certificates: the hostnames on which
  # Cloudflare will actually ask for a client certificate. Without this, an
  # issued certificate is never requested during the handshake, so
  # cf.tls_client_auth.cert_verified is false for everyone and the rule below
  # blocks all traffic -- which is exactly what happened before this was added.
  #
  # Zone-level singleton: the list is the complete set for the zone, and the
  # import id is just the zone id. A second mTLS hostname in a zone is another
  # entry in protectedHosts, not another resource.
  #
  # mtls_certificate_id is omitted deliberately -- that selects an uploaded
  # custom CA, and these certificates come from the Cloudflare managed CA.
  resource.cloudflare_certificate_authorities_hostname_associations = perZone (
    zone: hosts: {
      zone_id = zones.${zone};
      hostnames = hosts;
    }
  );

  # A different setting, despite the similar name: this forwards the verified
  # client certificate to the origin in request headers. It does not cause one
  # to be requested -- the association above does that.
  resource.cloudflare_zero_trust_access_mtls_hostname_settings = perZone (
    zone: hosts: {
      zone_id = zones.${zone};
      settings = map (hostname: {
        inherit hostname;
        client_certificate_forwarding = true;
        china_network = false;
      }) hosts;
    }
  );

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
  # This is each zone's single http_request_firewall_custom entrypoint: further
  # rules for a zone append to its list below rather than declaring another
  # resource. The Free plan allows five. shamrock.systems' entrypoint is
  # declared by rook-ceph-public (modules/kubernetes/apps/rook-ceph.nix)
  # under the same attribute name, so adding the zone here merges the rules.
  resource.cloudflare_ruleset = builtins.listToAttrs (
    map (zone: {
      name = "${zoneKey zone}_firewall";
      value = {
        zone_id = zones.${zone};
        name = "custom firewall";
        kind = "zone";
        phase = "http_request_firewall_custom";
        rules = [
          {
            description = "Require mTLS for Home Assistant";
            expression = "(not cf.tls_client_auth.cert_verified or cf.tls_client_auth.cert_revoked) and (${
              hostMatch protectedHosts.${zone}
            })";
            action = "block";
            enabled = true;
          }
        ];
      };
    }) (builtins.attrNames protectedHosts)
  );
}
