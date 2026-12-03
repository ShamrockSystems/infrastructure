# Workload identity against the cluster's Keycloak (./keycloak.nix): what a
# pod needs to trade its Kubernetes ServiceAccount token for a Keycloak
# access token, with no client secret anywhere.
#
#   1. Declare the client, next to the app (any `k8s` aspect of the cluster):
#        shamrock.keycloak.workloads.<client id> = {
#          namespace = "<ns>";
#          serviceAccount = "<sa>";   # its own, never `default`
#        };
#   2. Give the pod that ServiceAccount, `volume` and `volumeMount` below.
#   3. POST to `tokenUrl`:
#        grant_type=client_credentials
#        client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer
#        client_assertion=<contents of tokenPath, re-read every time>
#
# The kubelet rotates the projected token before it expires, so read the file
# on every request rather than once at start. The audience is the realm's
# issuer URL, which is what Keycloak checks; 600 s is the shortest lifetime
# Kubernetes issues, and Keycloak's docs ask for short ones because a service
# account token can be replayed until it expires.
#
#   let wi = import ./_workload-identity.nix; in ... wi.volume ... wi.tokenUrl
let
  realm = "shamrock";
  publicName = "id.shamrock.systems";
  namespace = "keycloak";
  # The Keycloak CR's Service (<CR name>-service), in-cluster and in the mesh.
  # `iss` stays the public URL (hostname.backchannelDynamic in ./keycloak.nix).
  serviceUrl = "http://keycloak-service.${namespace}.svc.cluster.local:8080";
  tokenDir = "/var/run/secrets/keycloak";
in
rec {
  inherit
    realm
    publicName
    namespace
    serviceUrl
    ;

  issuer = "https://${publicName}/realms/${realm}";
  tokenUrl = "${serviceUrl}/realms/${realm}/protocol/openid-connect/token";
  tokenPath = "${tokenDir}/token";

  volume = {
    name = "keycloak-token";
    projected.sources = [
      {
        serviceAccountToken = {
          audience = issuer;
          expirationSeconds = 600;
          path = "token";
        };
      }
    ];
  };

  volumeMount = {
    name = "keycloak-token";
    mountPath = tokenDir;
    readOnly = true;
  };
}
