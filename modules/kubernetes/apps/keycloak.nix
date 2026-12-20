# Keycloak: the estate's identity provider, at https://id.shamrock.systems,
# in the hellebore cluster. It replaced Pocket ID on greennet (2026-12-03).
#
# Two jobs:
#
#   people     passkey logins, as with Pocket ID. Cloudflare Access trusts
#              the `shamrock` realm (modules/tofu/cloudflare/_terranix/
#              idps.nix) through the `cloudflare-access` client, and Access
#              gates WARP enrollment and every operator-only app.
#   workloads  pods authenticate with their projected ServiceAccount token
#              instead of a client secret: Keycloak's `kubernetes` identity
#              provider trusts the cluster's service-account issuer, and each
#              workload is a client using "Signed JWT - Federated"
#              (federated-jwt), bound to one ServiceAccount. Supported and on
#              by default since Keycloak 26.6. How a pod uses it:
#              ./_workload-identity.nix.
#
# Why in the cluster, and the risk taken (operator's call, 2026-12-03):
# Pocket ID sat on greennet because greennet failing takes everything down
# anyway, so an IdP there added no new way to be locked out. Keycloak here
# gets CNPG Postgres on Ceph, two replicas that ride out the one-node-at-a-
# time reboots, Argo-driven config, and workload identity with no extra
# exposure: inside the cluster Keycloak reads the issuer's discovery
# document and JWKS from https://kubernetes.default.svc.cluster.local with
# its own ServiceAccount token (the default system:service-account-issuer-
# discovery binding covers every ServiceAccount), so the API server's flags,
# anonymous auth and RBAC stay as they are. The cost: it is the ONLY Access
# IdP, with no break-glass, so a cluster outage (etcd, Cilium, Istio, CNPG,
# Ceph, a bad sync) stops new Access sessions everywhere -- WARP enrollment,
# ssh to dandelion0, herdr and kerria -- until the operator is home and on the
# LAN. Existing sessions run out their session_duration.
#
#   browser / Access -> Cloudflare -> hellebore tunnel -> Istio Gateway
#     -> HTTPRoute id.shamrock.systems (/realms/shamrock*, /resources* only)
#     -> keycloak-service:8080 (2 pods) -> keycloak-db (CNPG, 3 instances)
#   workload pod -> keycloak-service (mesh) .../realms/shamrock/.../token
#   Keycloak -> kubernetes.default.svc.cluster.local (discovery + JWKS)
#   edp-keycloak-operator -> keycloak-service (admin API, client credentials)
#
# Three operators' worth of parts, all in namespace `keycloak`, one Argo
# app, ordered by sync wave:
#
#   wave 0  the official keycloak-operator (CRDs and Deployment, from
#           keycloak/keycloak-k8s-resources), the edp-keycloak-operator
#           chart, the `keycloak-db` CNPG Cluster and its policy.
#   wave 1  the Keycloak CR: the server itself, and its Service.
#   wave 2  the HTTPRoute to that Service, and a KeycloakRealmImport that creates the `shamrock` realm with its
#           passkey policy. It runs once; it never updates a realm that
#           exists. It is there only for what edp cannot express (the
#           WebAuthn passwordless policy has no field in its KeycloakRealm).
#   wave 3  edp's CRs: its Keycloak connection, the realm's settings, the
#           Access client, the Kubernetes IdP and the workload clients.
#
# Waves 1-3 depend on Argo health checks for k8s.keycloak.org kinds
# (./argocd.nix): without them a KeycloakRealmImport counts as healthy the
# moment it exists, edp would create a bare `shamrock` realm first, and the
# import would then skip it, leaving passkeys off. edp's realm handler adopts
# a realm that exists and updates it by GET, merge, PUT (pkg/realmbuilder,
# v1.36.0), so the seeded policy survives its reconciles.
#
# Why edp for configuration (decided with the operator, 2026-12-03): every
# client, the IdP and the realm settings are CRs in this file, synced and
# drift-corrected (successReconcileTimeout) like anything else. The official
# operator's own config story is a create-only realm import plus preview
# client CRs. keycloak-config-cli was the alternative. edp reaches the admin
# API over the in-cluster Service, so nothing crosses a firewall. Its
# security caveat: it resolves `$secret:key` references with its own
# ServiceAccount, so anyone who can write its CRs can send this namespace's
# Secrets to a host they name. The allowlist below limits destinations to
# this Keycloak, and only Argo writes here.
#
# Admin access:
#   - edp: a master-realm service-account client, `edp-keycloak-operator`,
#     created by Keycloak's bootstrap from the `keycloak-edp-admin` Secret
#     (bootstrapAdmin.service), whose secret is in sops (keycloak-node,
#     below). Keycloak calls bootstrap admins "temporary"; this one stays.
#   - people: no public admin console. The HTTPRoute serves only the
#     `shamrock` realm and static resources, so /admin and /realms/master
#     are not reachable from outside. Use
#       kubectl -n keycloak port-forward svc/keycloak-service 8080
#     and http://localhost:8080/admin (hostname.admin). hostname.admin alone
#     only serves the console there: its login still went to the master
#     realm at the public hostname, which the HTTPRoute blocks, and the
#     console hung on "Timeout when waiting for 3rd party check iframe
#     message" (2026-12-03). So the master realm's frontendUrl is the same
#     address (edp sets it), and master's issuer is http://localhost:8080.
#     edp is unaffected: it gets and checks its tokens against master on
#     the internal Service, where that frontend URL is what Keycloak uses.
#     The first login is the operator-generated `temp-admin`:
#       kubectl -n keycloak get secret keycloak-initial-admin \
#         -o jsonpath='{.data.password}' | base64 -d
#     Create a permanent master admin with a passkey, then delete temp-admin.
#
# People and passkeys: the realm keeps Keycloak's built-in browser flow. Since
# 26.4 passkeys live in the username/password form itself (autofill, and a
# "Sign in with passkey" button) once the realm's passwordless policy has
# passkeys enabled. A custom flow with a WebAuthn step after the form was
# rejected: the password form skips itself after a passkey login, but the
# WebAuthn authenticator does not, so it would ask twice. No SMTP, so
# onboarding (operator's call): an admin creates the user with a temporary
# password and the required action "Webauthn Register Passwordless"; the user
# registers a passkey at first login; the admin then deletes the password,
# leaving the passkey as the only way in. RP ID is id.shamrock.systems, not
# shamrock.systems, so app subdomains cannot ask for assertions.
#
# Proxying: Cloudflare ends TLS; Keycloak listens on HTTP and the hop from the
# Gateway rides the mesh. hostname is the full public URL, so every URL and
# `iss` comes from it whatever the request said, and workloads and edp
# reach the internal Service all the same. hostname.backchannelDynamic was
# on at first and is off on purpose: it builds the discovery document's
# backchannel URLs (token, JWKS) from the request, and the Istio Gateway
# overwrites X-Forwarded-Proto with its own `http`, so the public document
# advertised http:// endpoints (2026-12-03). Keycloak honours the header
# when called directly; the Gateway's overwrite is left alone, as it is
# shared. X-Forwarded-* are trusted from pod addresses only.
#
# The operator's NetworkPolicy (on by default) admits only Keycloak's own
# ports; in the ambient mesh every connection arrives on 15008 (HBONE), so
# allow-hbone opens that on the same pods, as for Argo CD (./argocd.nix).
# Unlike Argo's, it must not select the whole namespace: nothing else here
# is isolated, and a policy selecting a pod is what isolates it.
#
# Monitoring (INFRA-13): the Keycloak CR sets `metrics-enabled` and
# `serviceMonitor.enabled`, so Keycloak serves Prometheus metrics on its
# management port 9000 at /metrics and the operator creates a ServiceMonitor
# `keycloak` selecting `keycloak-service` port `management` (9000). The VM
# operator converts it to a VMServiceScrape in this namespace, which VMAgent
# picks up (`selectAllByDefault`); the conversion drops `scrapeProtocols`
# (`OpenMetricsText1.0.0`) and VMAgent reads Keycloak's Prometheus text
# format with its default. The operator's NetworkPolicy already admits TCP
# 9000 from any source; the helper-generated `allow-monitoring` NetworkPolicy
# adds the explicit rule from the `monitoring` namespace via
# ./_monitoring.nix (`spec.networkPolicy.management` stays unset until the
# operator's empty-list semantics are verified), and `allow-hbone` remains
# for ambient traffic. keycloak-db metrics are the CNPG PodMonitor and
# AuthorizationPolicy rule below (INFRA-13-B).
#
# Dashboards: Keycloak's two official dashboards from
# keycloak/keycloak-grafana-dashboard (main at commit f819507c, 2026-03-18:
# troubleshooting and capacity planning) are pinned as GrafanaDashboards
# `keycloak-troubleshooting` and `keycloak-capacity-planning` in the Apps
# folder through ./_grafana-dashboard.nix. Their DS_PROMETHEUS input maps to
# VictoriaMetrics. No upstream PrometheusRule objects are shipped by Keycloak.
#
# Keycloak operator 26.8.2 checks for the ServiceMonitor CRD when it first
# reconciles a CR with metrics enabled and caches the answer
# (KeycloakServiceMonitorDependentResource.ActivationCondition): if a fresh
# cluster starts Keycloak before ./victoria-metrics.nix's prometheus-operator
# CRDs exist, restart the Keycloak operator once. On hellebore the CRDs are
# already established.
#
# No database backups yet: losing keycloak-db means recreating users and
# passkeys and re-issuing the Access client secret. Follow-up: CNPG backups
# to an RGW bucket.
#
# Versions (2026-12-20): Keycloak and its operator 26.8.3, the security
# release that fixes CVE-2026-114461 (0-click account takeover through the
# WebAuthn passwordless authenticator, our login) and CVE-2026-127227 (broker
# login account takeover), among 23 Keycloak CVEs; nixpkgs is still on
# 26.8.2. Its migration notes touch nothing configured here (no PAR, CIBA,
# SCIM, SAML, organizations, SMTP or session-note mappers; edp is a full
# admin; redirect URIs are exact https or loopback). edp-keycloak-operator 1.36.0 (supports Keycloak 26.4-26.8; bump them
# together). Helm never upgrades CRDs, and neither does Argo for a chart's
# crds/ directory beyond what server-side apply does; check edp's upgrade
# notes on a bump. PostgreSQL 18.7, attic-db's image.
{
  cloudflare,
  secrets,
  ...
}:
let
  wi = import ./_workload-identity.nix;
  monitoring = import ./_monitoring.nix;
  cnpgBackup = import ./_cnpg-backup.nix;
  inherit (wi) namespace realm publicName;

  keycloakVersion = "26.8.3";
  keycloakImage = "quay.io/keycloak/keycloak:${keycloakVersion}@sha256:d4b6ba7b426d96b94d4b47d631d6eaa435c86a4857785491522aec92c51bc222";
  operatorImage = "quay.io/keycloak/keycloak-operator:${keycloakVersion}@sha256:911d7a9f5616f9a5556fe61eb43e99f7de67159eafae849830827b73882f7906";
  edpVersion = "1.36.0";
  edpImageTag = "${edpVersion}@sha256:5af96092e7155ca73cc0d8ae66ec622312bacc1578ccc06af8e6f8ce330fc20a";
  postgresImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f";

  # The Access team's callback (the redirect any Access login shows).
  accessCallback = "https://shamrock.cloudflareaccess.com/cdn-cgi/access/callback";

  edpAdminClientId = "edp-keycloak-operator";
  # Where the admin console is reached: a port-forward (see the header).
  adminUrl = "http://localhost:8080";
  serviceHost = "keycloak-service.${namespace}.svc.cluster.local";

  wave = n: { "argocd.argoproj.io/sync-wave" = toString n; };
  # A kind the same sync brings: skip the dry run that would fail before its
  # CRD is served; the retry lands it.
  crKind = n: wave n // { "argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true"; };

  workloadOptions =
    { lib, ... }:
    {
      options.shamrock.keycloak.workloads = lib.mkOption {
        description = ''
          Keycloak clients that authenticate with a Kubernetes ServiceAccount
          token (federated-jwt), keyed by client id. See
          ./_workload-identity.nix.
        '';
        default = { };
        type = lib.types.attrsOf (
          lib.types.submodule {
            options = {
              namespace = lib.mkOption {
                type = lib.types.str;
                description = "Namespace of the ServiceAccount.";
              };
              serviceAccount = lib.mkOption {
                type = lib.types.str;
                description = "The ServiceAccount the client is bound to. One per client, never `default`.";
              };
              realmRoles = lib.mkOption {
                type = lib.types.nullOr (lib.types.listOf lib.types.str);
                default = null;
                description = "Realm roles of the client's service account; null leaves them unmanaged.";
              };
              audiences = lib.mkOption {
                type = lib.types.listOf lib.types.str;
                default = [ ];
                description = ''
                  Extra `aud` values in the client's access tokens, one
                  audience mapper each, so a relying party can require a
                  token meant for it (OpenBao's `keycloak` login: "openbao").
                '';
              };
            };
          }
        );
      };

      options.shamrock.keycloak.webClients = lib.mkOption {
        description = ''
          OIDC clients for people's browser logins (authorization code,
          with PKCE where the app supports it), keyed by client id,
          confidential unless `public`. For a confidential one, Keycloak
          generates the secret; edp stores it in the Secret
          `keycloak-client-web-<client id>-secret` (key `clientSecret`) in
          this namespace, and the app's operator copies it into the app's
          sops file once. Its one home is Keycloak: deleting the client
          makes a new secret.
        '';
        default = { };
        type = lib.types.attrsOf (
          lib.types.submodule {
            options = {
              name = lib.mkOption {
                type = lib.types.str;
                description = "Shown on Keycloak's consent and account pages.";
              };
              redirectUris = lib.mkOption {
                type = lib.types.listOf lib.types.str;
                description = "Exact callback URLs.";
              };
              pkce = lib.mkOption {
                type = lib.types.bool;
                default = true;
                description = "Require PKCE (S256). Off only for an app that cannot send it; the client secret still protects the code exchange.";
              };
              public = lib.mkOption {
                type = lib.types.bool;
                default = false;
                description = ''
                  A public client: no secret, so nothing to copy into sops;
                  PKCE (required with it) and the exact redirect URIs are
                  what bind a code to the app.
                '';
              };
              audiences = lib.mkOption {
                type = lib.types.listOf lib.types.str;
                default = [ ];
                description = "Extra `aud` values in the client's access tokens, as for workloads.";
              };
            };
          }
        );
      };
    };
in
{
  # ── The cluster (day-2, Argo CD).
  den.aspects.keycloak.k8s =
    {
      cluster,
      config,
      lib,
      pkgs,
      ...
    }:
    let
      # From keycloak/keycloak-k8s-resources, the upstream source of these
      # manifests (Keycloak's releases don't attach them). Its release tags are
      # generated commits that upstream re-creates when it rebuilds a release:
      # 26.8.2 was re-tagged on 2026-12-14, the same release (Keycloak commit
      # e514445f, Quarkus 3.40.1.1) with a new app.quarkus.io/build-timestamp,
      # which broke the hash. The timestamp lines are dropped before hashing, so
      # a rebuild-only re-tag still matches and any other change still fails.
      # Nothing reads the annotation; the CRDs carry none.
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };
      keycloakDashboards = [
        (mkDashboard {
          name = "keycloak-troubleshooting";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/keycloak/keycloak-grafana-dashboard/f819507c13206e9b0d2ca0b95470bac605361a43/dashboards/keycloak-troubleshooting-dashboard.json";
          hash = "sha256-HASaVgwkAsi4qCn1qo0mWZ6MnmdIpeMdCKTqCvrSwac=";
          inputNames = [ "DS_PROMETHEUS" ];
        })
        (mkDashboard {
          name = "keycloak-capacity-planning";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/keycloak/keycloak-grafana-dashboard/f819507c13206e9b0d2ca0b95470bac605361a43/dashboards/keycloak-capacity-planning-dashboard.json";
          hash = "sha256-cVwyeZMTLlJeKGzDmgHQrOcXVFHWYMq7nhziu4IxO5Y=";
          inputNames = [ "DS_PROMETHEUS" ];
        })
      ];
      fetchManifest =
        file: hash:
        pkgs.fetchurl {
          url = "https://raw.githubusercontent.com/keycloak/keycloak-k8s-resources/${keycloakVersion}/kubernetes/${file}";
          postFetch = ''
            sed -i '/app\.quarkus\.io\/build-timestamp:/d' "$out"
          '';
          inherit hash;
        };

      # The operator's Deployment and RBAC, as objects, so the image can be
      # pinned by digest. Its ClusterRoleBinding names namespace `keycloak`.
      operatorObjects = lib.importJSON (
        pkgs.runCommand "keycloak-operator.json" { nativeBuildInputs = [ pkgs.yq-go ]; } ''
          yq eval-all --output-format=json '[select(. != null)]' \
            ${fetchManifest "kubernetes.yml" "sha256-/Bq22oILEptTDBEgtG++Jg8OQcytss8CXXMSKD/Qq0k="} > $out
        ''
      );
      pinImage =
        container:
        container
        // {
          image = operatorImage;
          imagePullPolicy = "IfNotPresent";
          env = map (
            e:
            if
              lib.elem e.name [
                "RELATED_IMAGE_KEYCLOAK"
                "kc.operator.keycloak.image"
              ]
            then
              e // { value = keycloakImage; }
            else
              e
          ) container.env;
        };
      patchOperator =
        o:
        if o.kind == "Deployment" then
          lib.recursiveUpdate o {
            spec.template.spec.containers = map pinImage o.spec.template.spec.containers;
          }
        else
          o;

      keycloakLabels = {
        app = "keycloak";
        "app.kubernetes.io/instance" = "keycloak";
      };

      principal = ns: sa: "cluster.local/ns/${ns}/sa/${sa}";
      realmRef = {
        name = realm;
        kind = "KeycloakRealm";
      };

      audienceMappers =
        audiences:
        map (aud: {
          name = "audience-${aud}";
          protocol = "openid-connect";
          protocolMapper = "oidc-audience-mapper";
          config = {
            "included.custom.audience" = aud;
            "access.token.claim" = "true";
            "id.token.claim" = "false";
            "introspection.token.claim" = "true";
          };
        }) audiences;

      webClient = name: c: {
        apiVersion = "v1.edp.epam.com/v1";
        kind = "KeycloakClient";
        metadata = {
          name = "web-${name}";
          inherit namespace;
          annotations = crKind 3;
        };
        spec = {
          inherit realmRef;
          clientId = name;
          inherit (c) redirectUris;
          inherit (c) name public;
          # No `secret`: edp generates one (see the option). It then writes
          # the Secret's reference into spec.secret, a field Argo does not
          # own, so the two do not fight over it.
          standardFlowEnabled = true;
          directAccess = false;
          implicitFlowEnabled = false;
          webOrigins = [ ];
          attributes = {
            "pkce.code.challenge.method" = if c.pkce || c.public then "S256" else "";
            "post.logout.redirect.uris" = "+";
          };
        }
        // lib.optionalAttrs (c.audiences != [ ]) { protocolMappers = audienceMappers c.audiences; };
      };

      workloadClient = name: w: {
        apiVersion = "v1.edp.epam.com/v1";
        kind = "KeycloakClient";
        metadata = {
          name = "workload-${name}";
          inherit namespace;
          annotations = crKind 3;
        };
        spec = {
          inherit realmRef;
          clientId = name;
          description = "Workload identity for system:serviceaccount:${w.namespace}:${w.serviceAccount}";
          clientAuthenticatorType = "federated-jwt";
          attributes = {
            "jwt.credential.issuer" = "kubernetes";
            "jwt.credential.sub" = "system:serviceaccount:${w.namespace}:${w.serviceAccount}";
            "post.logout.redirect.uris" = "+";
          };
          public = false;
          standardFlowEnabled = false;
          directAccess = false;
          implicitFlowEnabled = false;
          # edp writes a generated secret into spec.secret; Keycloak never
          # accepts it from a federated-jwt client, and Argo does not own the
          # field, so the two do not fight over it.
          serviceAccount = {
            enabled = true;
          }
          // lib.optionalAttrs (w.realmRoles != null) { inherit (w) realmRoles; };
        }
        // lib.optionalAttrs (w.audiences != [ ]) { protocolMappers = audienceMappers w.audiences; };
      };
    in
    {
      imports = [ workloadOptions ];

      applications.keycloak = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";
        # The CRDs are too big for client-side apply's last-applied
        # annotation; the CRs are kinds this same sync brings.
        syncPolicy = {
          syncOptions.serverSideApply = true;
          retry = {
            limit = 10;
            backoff = {
              duration = "30s";
              factor = 2;
              maxDuration = "10m";
            };
          };
        };

        # Keycloak's pods, and the realm-import Job, which runs with the same
        # pod template. Its token is mounted: the Kubernetes IdP reads the
        # issuer's discovery document and JWKS with it.
        resources.serviceAccounts.keycloak = { };

        # See the header (mesh). Only the pods the operator's policy
        # isolates: an empty selector would isolate every pod here, and cut
        # the API server off from edp's webhook (2026-12-03).
        resources.networkPolicies.allow-hbone.spec = {
          podSelector.matchLabels = keycloakLabels;
          policyTypes = [ "Ingress" ];
          ingress = [
            {
              ports = [
                {
                  protocol = "TCP";
                  port = 15008;
                }
              ];
            }
          ];
        };

        # Metrics scrape from VMAgent in `monitoring` (./_monitoring.nix) on
        # the management port, alongside the operator's own
        # keycloak-network-policy (which already allows TCP 9000 from any
        # source; `spec.networkPolicy.management` is deliberately left unset
        # until the operator's empty-list semantics are verified). Built from
        # the shared helper so the namespace and port cannot drift;
        # allow-hbone above remains for ambient traffic.
        resources.networkPolicies.allow-monitoring.spec = {
          podSelector.matchLabels = keycloakLabels;
          policyTypes = [ "Ingress" ];
          ingress = [ (monitoring.allowMonitoringIngress [ 9000 ]) ];
        };

        # edp-keycloak-operator, managing realms in this namespace only
        # (clusterReconciliationEnabled is off).
        helm.releases.edp-keycloak-operator = {
          chart = pkgs.fetchurl {
            url = "https://epam.github.io/edp-helm-charts/stable/packages/keycloak-operator-${edpVersion}.tgz";
            hash = "sha256-QOF03TryxhZ8Aho4wljY7GZ6LSHYfZCTrgw00XDmcgs=";
          };
          values = {
            # The chart names its Deployment after this; the default,
            # keycloak-operator, is the official operator's in this
            # namespace.
            name = "edp-keycloak-operator";
            image.tag = edpImageTag;
            clusterDomain = cluster.domain;
            # Owner references from realms to their children are legacy and
            # would let deleting one CR cascade.
            enableOwnerRef = false;
            allowedDestinationHosts = [ serviceHost ];
            enforceDestinationAllowlist = true;
            # Drift correction for realms and clients; off by default.
            successReconcileTimeout = "10m";
          };
        };

        yamls =
          map builtins.toJSON (
            map patchOperator operatorObjects
            ++ [
              {
                apiVersion = "postgresql.cnpg.io/v1";
                kind = "Cluster";
                metadata = {
                  name = "keycloak-db";
                  inherit namespace;
                };
                spec = {
                  instances = 3;
                  imageName = postgresImage;
                  # Keycloak keeps its pool open, so a planned stop would
                  # otherwise wait out the default 180 s (attic-db's lesson).
                  smartShutdownTimeout = 15;
                  bootstrap.initdb = {
                    database = "keycloak";
                    owner = "keycloak";
                  };
                  storage = {
                    size = "5Gi";
                    storageClass = "ceph-block";
                  };
                  # Nightly cold volume-snapshot backups (./_cnpg-backup.nix).
                  backup = cnpgBackup.spec;
                  resources = {
                    requests = {
                      cpu = "100m";
                      memory = "256Mi";
                    };
                    limits.memory = "1Gi";
                  };
                };
              }
              # 5432 only from Keycloak (pods and import Job) and the
              # instances; the instance manager only from the CNPG operator
              # and the instances; instance metrics only from VMAgent
              # (./_monitoring.nix). As for attic-db (./nix-cache.nix).
              {
                apiVersion = "security.istio.io/v1";
                kind = "AuthorizationPolicy";
                metadata = {
                  name = "keycloak-db";
                  inherit namespace;
                };
                spec = {
                  selector.matchLabels."cnpg.io/cluster" = "keycloak-db";
                  action = "ALLOW";
                  rules = [
                    {
                      from = [
                        {
                          source.principals = [
                            (principal namespace "keycloak")
                            (principal namespace "keycloak-db")
                          ];
                        }
                      ];
                      to = [ { operation.ports = [ "5432" ]; } ];
                    }
                    {
                      from = [
                        {
                          source.principals = [
                            (principal "cnpg-system" "cnpg")
                            (principal namespace "keycloak-db")
                          ];
                        }
                      ];
                      to = [ { operation.ports = [ "8000" ]; } ];
                    }
                    (monitoring.allowVmagent cluster [ 9187 ])
                  ];
                };
              }
              (monitoring.cnpgPodMonitor {
                name = "keycloak-db";
                inherit namespace;
              })
              (cnpgBackup.scheduledBackup {
                name = "keycloak-db";
                inherit namespace;
                minute = 0;
              })
              {
                apiVersion = "k8s.keycloak.org/v2beta1";
                kind = "Keycloak";
                metadata = {
                  name = "keycloak";
                  inherit namespace;
                  annotations = crKind 1;
                };
                spec = {
                  instances = 2;
                  image = keycloakImage;
                  # The stock image, not one built with `kc.sh build`; an
                  # explicit image would otherwise be started --optimized.
                  startOptimized = false;
                  # All on by default in 26.8; named because the design
                  # depends on them.
                  features.enabled = [
                    "passkeys"
                    "client-auth-federated"
                    "kubernetes-service-accounts"
                  ];
                  db = {
                    vendor = "postgres";
                    host = "keycloak-db-rw";
                    database = "keycloak";
                    usernameSecret = {
                      name = "keycloak-db-app";
                      key = "username";
                    };
                    passwordSecret = {
                      name = "keycloak-db-app";
                      key = "password";
                    };
                  };
                  http.httpEnabled = true;
                  hostname = {
                    hostname = "https://${publicName}";
                    admin = adminUrl;
                    # Not backchannelDynamic: see the header (Proxying).
                  };
                  proxy.headers = "xforwarded";
                  additionalOptions = [
                    {
                      name = "proxy-trusted-addresses";
                      value = "${cluster.pods.ipv4},${cluster.pods.ipv6}";
                    }
                    {
                      name = "metrics-enabled";
                      value = "true";
                    }
                  ];
                  ingress.enabled = false;
                  # The operator creates ServiceMonitor `keycloak` selecting
                  # `keycloak-service` port `management` (9000) on /metrics
                  # (verified against Keycloak operator 26.8.2 and VM operator
                  # v0.76.0 conversion; see the header). interval and
                  # scrapeTimeout use the 30s/10s defaults.
                  serviceMonitor.enabled = true;
                  bootstrapAdmin.service.secret = "keycloak-edp-admin";
                  resources = {
                    requests = {
                      cpu = "250m";
                      memory = "1Gi";
                    };
                    limits.memory = "2Gi";
                  };
                  scheduling.topologySpreadConstraints = [
                    {
                      maxSkew = 1;
                      topologyKey = "kubernetes.io/hostname";
                      whenUnsatisfiable = "ScheduleAnyway";
                      labelSelector.matchLabels = keycloakLabels;
                    }
                  ];
                  unsupported.podTemplate.spec.serviceAccountName = "keycloak";
                };
              }
              {
                apiVersion = "k8s.keycloak.org/v2beta1";
                kind = "KeycloakRealmImport";
                metadata = {
                  name = realm;
                  inherit namespace;
                  annotations = crKind 2;
                };
                spec = {
                  keycloakCRName = "keycloak";
                  realm = {
                    inherit realm;
                    enabled = true;
                    displayName = "Shamrock";
                    # Passkeys in the login form (see the header). Resident
                    # key and user verification are already "required" by
                    # Keycloak's passwordless defaults; restated so the seed
                    # says what the realm is.
                    webAuthnPolicyPasswordlessRpEntityName = "Shamrock";
                    webAuthnPolicyPasswordlessRpId = publicName;
                    webAuthnPolicyPasswordlessPasskeysEnabled = true;
                    webAuthnPolicyPasswordlessResidentKey = "required";
                    webAuthnPolicyPasswordlessUserVerificationRequirement = "required";
                  };
                };
              }
              # ── edp: everything else about the realm.
              {
                apiVersion = "v1.edp.epam.com/v1";
                kind = "Keycloak";
                # Not `keycloak`: the official operator's server CR has that
                # name, in another API group.
                metadata = {
                  name = "keycloak-api";
                  inherit namespace;
                  annotations = crKind 3;
                };
                spec = {
                  url = "http://${serviceHost}:8080";
                  auth.clientCredentials = {
                    clientId.value = edpAdminClientId;
                    clientSecretRef = {
                      name = "keycloak-edp-admin";
                      key = "client-secret";
                    };
                  };
                };
              }
              {
                apiVersion = "v1.edp.epam.com/v1";
                kind = "KeycloakRealm";
                metadata = {
                  name = realm;
                  inherit namespace;
                  annotations = crKind 3;
                };
                spec = {
                  realmName = realm;
                  keycloakRef = {
                    name = "keycloak-api";
                    kind = "Keycloak";
                  };
                  displayName = "Shamrock";
                  # Every flag written out: edp writes an omitted one as false.
                  login = {
                    userRegistration = false;
                    forgotPassword = false;
                    rememberMe = true;
                    emailAsUsername = false;
                    loginWithEmail = true;
                    duplicateEmails = false;
                    verifyEmail = false;
                    editUsername = false;
                  };
                  bruteForceDetection = {
                    bruteForceProtected = true;
                    permanentLockout = false;
                    failureFactor = 10;
                    waitIncrementSeconds = 60;
                    maxFailureWaitSeconds = 900;
                    minimumQuickLoginWaitSeconds = 60;
                    quickLoginCheckMilliSeconds = 1000;
                    maxDeltaTimeSeconds = 43200;
                  };
                  # Login and admin events, for "who signed in, from where".
                  realmEventConfig = {
                    eventsEnabled = true;
                    eventsExpiration = 2592000;
                    eventsListeners = [ "jboss-logging" ];
                    adminEventsEnabled = true;
                    adminEventsDetailsEnabled = false;
                  };
                };
              }
              # The master realm's own frontend URL: the admin console's, so
              # admin logins stay on the port-forward (see the header). Only
              # this field is set, and edp leaves unset ones alone (and never
              # deletes `master`).
              {
                apiVersion = "v1.edp.epam.com/v1";
                kind = "KeycloakRealm";
                metadata = {
                  name = "master";
                  inherit namespace;
                  annotations = crKind 3 // {
                    "edp.epam.com/preserve-resources-on-deletion" = "true";
                  };
                };
                spec = {
                  realmName = "master";
                  keycloakRef = {
                    name = "keycloak-api";
                    kind = "Keycloak";
                  };
                  frontendUrl = adminUrl;
                };
              }
              # Cloudflare Access's OIDC client. Its secret is in sops twice:
              # here (keycloak-node) and in operator-only cloudflare.yaml.
              {
                apiVersion = "v1.edp.epam.com/v1";
                kind = "KeycloakClient";
                metadata = {
                  name = "cloudflare-access";
                  inherit namespace;
                  annotations = crKind 3;
                };
                spec = {
                  inherit realmRef;
                  clientId = "cloudflare-access";
                  name = "Cloudflare Access";
                  public = false;
                  secret = "$keycloak-cloudflare-access:client-secret";
                  standardFlowEnabled = true;
                  directAccess = false;
                  implicitFlowEnabled = false;
                  redirectUris = [ accessCallback ];
                  webOrigins = [ ];
                  attributes = {
                    "pkce.code.challenge.method" = "S256";
                    "post.logout.redirect.uris" = "+";
                  };
                };
              }
              # Trust the cluster's service-account issuer, for workload
              # clients. Inside the cluster Keycloak fetches the discovery
              # document and JWKS with its own token.
              {
                apiVersion = "v1.edp.epam.com/v1";
                kind = "KeycloakRealmIdentityProvider";
                metadata = {
                  name = "kubernetes";
                  inherit namespace;
                  annotations = crKind 3;
                };
                spec = {
                  inherit realmRef;
                  alias = "kubernetes";
                  providerId = "kubernetes";
                  displayName = "Kubernetes (${cluster.name})";
                  enabled = true;
                  hideOnLogin = true;
                  config.issuer = "https://kubernetes.default.svc.${cluster.domain}";
                };
              }
            ]
            ++ lib.mapAttrsToList workloadClient config.shamrock.keycloak.workloads
            ++ lib.mapAttrsToList webClient config.shamrock.keycloak.webClients
          )
          ++ [
            # Official operator CRDs, as published.
            (builtins.readFile (
              fetchManifest "keycloaks.k8s.keycloak.org-v1.yml" "sha256-IMUSR8tsvGFYCYyqvq9rQp3IwBbjWCn13dnEaLdYJmc="
            ))
            (builtins.readFile (
              fetchManifest "keycloakrealmimports.k8s.keycloak.org-v1.yml" "sha256-jVUuGGTXgRegflNUed2zbhakKyaVcmyHX0SCjhMj7dQ="
            ))
            # Unused here, but the operator runs their controllers and
            # will not start without them.
            (builtins.readFile (
              fetchManifest "keycloakoidcclients.k8s.keycloak.org-v1.yml" "sha256-FdkZmCLRkYQ4vR0JPu4+yEBuf50IN8RSf9bamcY7BYo="
            ))
            (builtins.readFile (
              fetchManifest "keycloaksamlclients.k8s.keycloak.org-v1.yml" "sha256-fGnRRvYQ88QKz0RmUY6JYVtvzn7ioD11zZO3qae/JZ4="
            ))
            (builtins.toJSON {
              apiVersion = "gateway.networking.k8s.io/v1";
              kind = "HTTPRoute";
              # After the Keycloak CR: its Service is the operator's, and Argo
              # counts a route whose backend is missing as failed, which
              # stopped the first sync at wave 0 (2026-12-03).
              metadata = {
                name = "keycloak";
                inherit namespace;
                annotations = wave 2;
              };
              spec = {
                parentRefs = [
                  {
                    name = "ingress";
                    namespace = "istio-ingress";
                  }
                ];
                hostnames = [ publicName ];
                rules = [
                  # Only the realm and its static assets; see the header.
                  {
                    matches = [
                      {
                        path = {
                          type = "PathPrefix";
                          value = "/realms/${realm}";
                        };
                      }
                      {
                        path = {
                          type = "PathPrefix";
                          value = "/resources";
                        };
                      }
                    ];
                    backendRefs = [
                      {
                        name = "keycloak-service";
                        port = 8080;
                      }
                    ];
                  }
                  # The bare name goes to the account console (passkeys).
                  {
                    matches = [
                      {
                        path = {
                          type = "Exact";
                          value = "/";
                        };
                      }
                    ];
                    filters = [
                      {
                        type = "RequestRedirect";
                        requestRedirect = {
                          scheme = "https";
                          path = {
                            type = "ReplaceFullPath";
                            replaceFullPath = "/realms/${realm}/account/";
                          };
                          statusCode = 302;
                        };
                      }
                    ];
                  }
                ];
              };
            })
          ]
          ++ map builtins.toJSON keycloakDashboards;
      };
    };

  # ── Hosts: every node (included by ../../aspects/hellebore-node.nix).
  den.aspects.keycloak-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
      sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
    in
    {
      options.shamrock.kubernetes.keycloak.secrets = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give Keycloak its sops secrets (`keycloak/edp-admin-client-secret` and `keycloak/cloudflare-access-client-secret` in the cluster's secrets file). Turn on once both are there.";
      };

      config = lib.mkIf cfg.keycloak.secrets {
        sops.secrets."keycloak/edp-admin-client-secret" = { inherit sopsFile; };
        sops.secrets."keycloak/cloudflare-access-client-secret" = { inherit sopsFile; };

        # Read by Keycloak's bootstrap (bootstrapAdmin.service: keys
        # client-id and client-secret) and by edp's Keycloak CR.
        shamrock.kubernetes.bootstrapSecrets."${namespace}/keycloak-edp-admin" = {
          literals.client-id = edpAdminClientId;
          files.client-secret = config.sops.secrets."keycloak/edp-admin-client-secret".path;
        };
        shamrock.kubernetes.bootstrapSecrets."${namespace}/keycloak-cloudflare-access".files.client-secret =
          config.sops.secrets."keycloak/cloudflare-access-client-secret".path;
      };
    };

  # ── Cloudflare: the public name, on the hellebore tunnel (./cloudflared.nix).
  # Included by greennet, like every cluster app's Cloudflare part. The
  # resource keeps the name it had when it pointed at greennet's tunnel and
  # Pocket ID, so the cutover updates the record in place.
  den.aspects.keycloak-public.cloudflare.resource.cloudflare_dns_record.shamrock_systems_id_cname = {
    zone_id = cloudflare.zones."shamrock.systems";
    name = publicName;
    type = "CNAME";
    content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
    proxied = true;
    ttl = 1;
  };
}
