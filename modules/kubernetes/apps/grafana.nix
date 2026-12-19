# Grafana for the operator at https://grafana.shamrock.systems, run by
# grafana-operator, with Keycloak SSO and the cluster's VictoriaMetrics and
# VictoriaLogs (./victoria-metrics.nix) as datasources.
#
#   browser -> Cloudflare (Access, operator policy) -> hellebore tunnel
#     -> Istio Gateway -> HTTPRoute grafana.shamrock.systems
#     -> grafana-service:3000 (2 pods) -> grafana-db (CNPG, 3 instances)
#   Grafana --generic_oauth--> Keycloak: the browser to the public realm,
#     the code exchange and userinfo to keycloak-service in the mesh
#   Grafana --> vmsingle-hellebore:8428, vlsingle-hellebore:9428 (in-cluster)
#   grafana-operator --admin API--> grafana-service:3000 (datasources,
#     dashboards)
#
# Three parts:
#
#   grafana-operator (k8s, Argo app `grafana-operator`, namespace
#                    `grafana-operator`) the operator's release manifest
#                    (CRDs, cluster-scoped RBAC, Deployment), fetched and
#                    pinned like keycloak.nix's operator: the release asset
#                    `kustomize-cluster_scoped.yaml` (its CRDs are
#                    `crds.yaml` too), its image pinned by digest. The Helm
#                    chart is only on ghcr as OCI, which nixidy can't fetch.
#                    Moved out of the manifest's own `grafana` namespace so
#                    the name isn't confused with Grafana's (`monitoring`).
#                    Own Argo app, so deleting the CRs never strands their
#                    finalizers without an operator (as for VictoriaMetrics).
#   grafana          (k8s, Argo app `grafana`, namespace `monitoring`) the
#                    Grafana CR, its CNPG database and policy, the Keycloak
#                    client and the Kyverno policy that clones its secret
#                    here, the datasources, the dashboards and the HTTPRoute.
#   grafana-public   (greennet, cloudflare) the proxied CNAME on the
#                    hellebore tunnel and the Access app (operator policy).
#
# The image: a Nix image of nixpkgs' Grafana with the two VictoriaMetrics
# plugins baked in (grafanaPlugins.victoriametrics-metrics-datasource and
# -logs-datasource, a linkFarm like the NixOS module's), not the operator's
# docker.io image. grafana-operator installs plugins from grafana.com at
# every pod start (GF_PLUGINS_PREINSTALL_SYNC), and Grafana crash-loops when
# it can't reach it (grafana-operator#1350); a datasource CR's `plugins`
# would do the same. A plugins directory shipped from a Nix image into the
# official image (an init container copying into an emptyDir) was the
# alternative; one image is simpler, has one home for the versions (this
# flake's nixpkgs: Grafana 13.0.13, plugins 0.24.0 and 0.26.3 on
# 2026-12-17), and arrives through attic like every day-2 Nix image.
# How it fits the operator's Deployment:
#   - spec.version takes a full image reference (anything with ':' or '/'),
#     so it names the `nix:0/nix/store/...` image.
#   - the operator passes `-config=/etc/grafana/grafana.ini` as args; the
#     entrypoint is `grafana server --homepath <share/grafana>`, which
#     accepts it (checked by running it, 2026-12-17).
#   - it forces [paths] plugins to /var/lib/grafana/plugins (an emptyDir),
#     so the image sets GF_PATHS_PLUGINS (environment beats the ini) to the
#     store path; Grafana loads both plugins from there, signatures valid,
#     backends started (checked 2026-12-17). Its provisioning path is
#     another store path holding the empty directories Grafana reads, so it
#     doesn't log an error for each.
#   - [plugins] preinstall_disabled and plugin_admin_enabled=false: nothing
#     is ever downloaded or installed at runtime.
#   - it runs as 10001 with a read-only root, which a Nix image is happy with.
#
# Two replicas on one database: sessions, users and dashboards are in
# grafana-db (CNPG, 3 instances, ceph-block), the AuthorizationPolicy lets
# only Grafana, the instances and the CNPG operator reach it (as for
# attic-db, ./nix-cache.nix), and a PDB keeps one pod through drains.
# Grafana evaluates no alerts: VMAlert alerts (./alerting.nix). The alerting
# UI is on only to browse the cluster's Alertmanager, a datasource here
# ([unified_alerting] enabled with execute_alerts=false: Grafana runs no rule
# and sends nothing, so the two pods need no alerting gossip between them;
# with the UI off, Grafana hides an Alertmanager datasource altogether).
#
# SSO. Two gates: Cloudflare Access (operator policy, Keycloak IdP) in front
# of the public name, then Grafana's own generic_oauth login against the
# `shamrock` realm, as the confidential client `grafana` with PKCE
# (./keycloak.nix webClients). Keycloak generates its secret; edp stores it
# as keycloak/keycloak-client-web-grafana-secret, and a Kyverno
# GeneratingPolicy clones it into `monitoring`, as ./projects.nix does, so
# nothing is copied into sops. Grafana reads it as an optional env var,
# and the operator restarts the pods when it appears or changes (it hashes
# every Secret its Deployment references).
#   - The browser goes to the public authorize URL; the code exchange and
#     userinfo go to keycloak-service in the mesh (the token's `iss` is the
#     public URL all the same: Keycloak's hostname is fixed).
#   - role_attribute_path gives GrafanaAdmin to keys.operatorKeycloakSub and
#     nothing to anyone else; role_attribute_strict refuses a login with no
#     role, so no other realm user gets in, even past Access.
#   - The login form is off and auto_login sends every visitor to Keycloak.
#   - Break-glass: the admin the operator generates
#     (`grafana-admin-credentials`, which grafana-operator itself uses for
#     the API). With the form off it works on the HTTP API, over a
#     port-forward:
#       kubectl -n monitoring port-forward svc/grafana-service 3000
#       pw=$(kubectl -n monitoring get secret grafana-admin-credentials \
#         -o jsonpath='{.data.GF_SECURITY_ADMIN_PASSWORD}' | base64 -d)
#       curl -u "admin:$pw" http://localhost:3000/api/users
#     (e.g. PUT /api/admin/users/<id>/permissions to restore an admin).
# The operator's one-time steps after the merge: `just tofu apply
# cloudflare` (the CNAME and the Access app), then open
# https://grafana.shamrock.systems: Access, then Keycloak, should land in
# Grafana as a Grafana server admin (Administration > Users shows it). If
# Grafana says "login failed", check that the Secret
# monitoring/keycloak-client-web-grafana-secret exists (Kyverno) and that
# the pods restarted after it did.
#
# Datasources: GrafanaDatasource CRs for VictoriaMetrics (the VM plugin type,
# the default) and VictoriaLogs (the logs plugin), at their in-cluster
# Services. No `plugins` on them: that would make the operator download.
# And the cluster's Alertmanager (./alerting.nix), Grafana's built-in
# `alertmanager` type with the Prometheus implementation, read-only as the
# others are (editable=false, provisioned by the operator): Alerting >
# Alert rules / Silences, choose "Alertmanager". It is not an alert
# destination for Grafana (handleGrafanaManagedAlerts off; there are none).
#
# Dashboards: GrafanaDashboard CRs with their JSON embedded at render time
# from pkgs.fetchurl (pinned), never `url:`, `grafanaCom` or `oci`, which
# fetch at reconcile time:
#   - VictoriaMetrics' own, in their VM-plugin variants (dashboards/vm/):
#     single-node, vmagent and operator from VictoriaMetrics v1.158.0;
#     VictoriaLogs single-node and vlagent from VictoriaLogs v1.56.0.
#   - kube-prometheus v0.19.0's Kubernetes dashboards
#     (manifests/grafana-dashboardDefinitions.yaml), less the Windows, AIX,
#     Darwin, multicluster, Prometheus, Alertmanager, Grafana and kube-proxy
#     ones (none of which exist here; Cilium replaces kube-proxy). Their
#     datasource variable and panel datasources are rewritten from type
#     `prometheus` to `victoriametrics-metrics-datasource`, the same change
#     VictoriaMetrics' own Makefile makes for dashboards/vm/, done here on
#     the JSON's `type` fields only rather than with sed.
#   They assume kube-prometheus' job names (`kubelet` for both kubelet and
#   cAdvisor, told apart by `metrics_path`; `apiserver`), which
#   ./victoria-metrics.nix uses, and the kubernetes-mixin recording rules
#   (`node_namespace_pod_container:...`, `namespace_workload_pod:...`),
#   which VMAlert records from kube-prometheus' rules (./alerting.nix, the
#   same release). The node ones need node_exporter's push (INFRA-9), the
#   scheduler and controller-manager ones INFRA-11's.
#
# Argo CD: v3.6.3 ships health checks for Grafana, GrafanaDashboard,
# GrafanaDatasource and GrafanaFolder (resource_customizations/
# grafana.integreatly.org), so ./argocd.nix needs none. Both apps use
# server-side apply: the CRDs and several dashboards are past client-side
# apply's 256 KiB annotation limit.
#
# Versions (2026-12-17): grafana-operator v5.26.0 (2026-11-16), Grafana
# 13.0.13 and the VictoriaMetrics plugins from nixpkgs 26.05, PostgreSQL
# 18.7 (the other CNPG clusters' image).
{ cloudflare, keys, ... }:
let
  namespace = "monitoring";
  operatorNamespace = "grafana-operator";
  publicName = "grafana.shamrock.systems";
  wi = import ./_workload-identity.nix;
  monitoring = import ./_monitoring.nix;
  cnpgBackup = import ./_cnpg-backup.nix;

  # The Grafana CR's name; the operator derives grafana-sa, grafana-service,
  # grafana-deployment, grafana-admin-credentials and the pod label
  # app=grafana from it.
  name = "grafana";
  clientId = "grafana";
  oidcSecretName = "keycloak-client-web-${clientId}-secret";
  instanceLabels.dashboards = name;

  operatorVersion = "v5.26.0";
  operatorImage = "ghcr.io/grafana/grafana-operator:${operatorVersion}@sha256:f7051c56e3e0d3581455c2755d3493d0c308e555e1b8604ce77bf6db7ed6c5df";
  vmVersion = "v1.158.0";
  vlVersion = "v1.56.0";
  kubePrometheusVersion = "v0.19.0";
  postgresImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f";

  # kube-prometheus dashboards kept (see the header for the ones left out).
  kubeDashboards = [
    "apiserver"
    "cluster-total"
    "controller-manager"
    "k8s-resources-cluster"
    "k8s-resources-namespace"
    "k8s-resources-node"
    "k8s-resources-nodes-overview"
    "k8s-resources-pod"
    "k8s-resources-workload"
    "k8s-resources-workloads-namespace"
    "kubelet"
    "namespace-by-pod"
    "namespace-by-workload"
    "node-cluster-rsrc-use"
    "node-rsrc-use"
    "nodes"
    "persistentvolumesusage"
    "pod-total"
    "scheduler"
    "workload-total"
  ];

  vmDatasourceType = "victoriametrics-metrics-datasource";
  vlDatasourceType = "victoriametrics-logs-datasource";
  vmDatasourceName = "VictoriaMetrics";

  wave = n: { "argocd.argoproj.io/sync-wave" = toString n; };
  principal = ns: sa: "cluster.local/ns/${ns}/sa/${sa}";

  retry = {
    limit = 10;
    backoff = {
      duration = "30s";
      factor = 2;
      maxDuration = "10m";
    };
  };
in
{
  den.aspects.grafana.k8s =
    {
      cluster,
      lib,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      # ── The operator: its release manifest, as objects.
      operatorManifest = pkgs.fetchurl {
        url = "https://github.com/grafana/grafana-operator/releases/download/${operatorVersion}/kustomize-cluster_scoped.yaml";
        hash = "sha256-V5p847V8CW+PZh64Lbf9V5rR2MMEsNof4iS0N078G9w=";
      };
      operatorObjects = lib.importJSON (
        pkgs.runCommand "grafana-operator-${operatorVersion}.json" { nativeBuildInputs = [ pkgs.yq-go ]; }
          ''
            yq eval-all --output-format=json '[select(. != null and .kind != "Namespace")]' \
              ${operatorManifest} > $out
          ''
      );
      # Into our namespace, with the image pinned by digest.
      patchOperator =
        o:
        let
          moved =
            o
            // lib.optionalAttrs (o.metadata ? namespace) {
              metadata = o.metadata // {
                namespace = operatorNamespace;
              };
            }
            // lib.optionalAttrs (o ? subjects) {
              subjects = map (
                s: s // lib.optionalAttrs (s ? namespace) { namespace = operatorNamespace; }
              ) o.subjects;
            };
        in
        if o.kind == "Deployment" then
          lib.recursiveUpdate moved {
            spec.template.spec.containers = map (
              c:
              c
              // {
                image = operatorImage;
                imagePullPolicy = "IfNotPresent";
              }
            ) o.spec.template.spec.containers;
          }
        else
          moved;

      # ── The Grafana image (see the header).
      grafana = pkgs.grafana;
      plugins = pkgs.linkFarm "grafana-plugins" (
        map
          (p: {
            name = p.pname;
            path = p;
          })
          [
            pkgs.grafanaPlugins.victoriametrics-metrics-datasource
            pkgs.grafanaPlugins.victoriametrics-logs-datasource
          ]
      );
      provisioning = pkgs.runCommand "grafana-provisioning-empty" { } ''
        mkdir -p $out/{alerting,dashboards,datasources,plugins}
      '';
      image = buildNixImage {
        name = "grafana";
        config = {
          entrypoint = [
            "${grafana}/bin/grafana"
            "server"
            "--homepath"
            "${grafana}/share/grafana"
          ];
          env = [
            "GF_PATHS_PLUGINS=${plugins}"
            "GF_PATHS_PROVISIONING=${provisioning}"
            "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
          ];
        };
      };

      # ── Dashboards, pinned (see the header).
      fetchDashboard =
        repo: version: path: hash:
        pkgs.fetchurl {
          url = "https://raw.githubusercontent.com/VictoriaMetrics/${repo}/${version}/dashboards/vm/${path}";
          inherit hash;
        };
      vmDashboards = {
        victoriametrics =
          fetchDashboard "VictoriaMetrics" vmVersion "victoriametrics.json"
            "sha256-xS+gN/3Kf8FM16J2EcA1qDx0NFcIllcW7/gCgBAW3xA=";
        vmagent =
          fetchDashboard "VictoriaMetrics" vmVersion "vmagent.json"
            "sha256-dtOxAy/mXTEZBAYtGGiGVdF9yrJz5MaNvwv3DkiJhIM=";
        victoriametrics-operator =
          fetchDashboard "VictoriaMetrics" vmVersion "operator.json"
            "sha256-E4/uHSMtRQTh+jN/b9+OmFWkgcgKxyKrgxCUuZPc1lc=";
        victorialogs =
          fetchDashboard "VictoriaLogs" vlVersion "victorialogs.json"
            "sha256-3DvNR0uCQ4I0XrxrORzpuECaptAikhFbfErauzBp9bM=";
        vlagent =
          fetchDashboard "VictoriaLogs" vlVersion "vlagent.json"
            "sha256-XqcFIEDOmfipb0cJwv+3p0G/RMN1upCEO4ZPsvLUt/0=";
      };
      kubePrometheusDashboards = pkgs.fetchurl {
        url = "https://raw.githubusercontent.com/prometheus-operator/kube-prometheus/${kubePrometheusVersion}/manifests/grafana-dashboardDefinitions.yaml";
        hash = "sha256-xb7Ajqj/Ncaqpn6K4w2f7mARyNslJIx/Yu1MlIbjuf0=";
      };

      # One directory of compact JSON files: VictoriaMetrics' as published,
      # kube-prometheus' with their datasource type rewritten.
      dashboardDir =
        pkgs.runCommand "grafana-dashboards"
          {
            nativeBuildInputs = [
              pkgs.jq
              pkgs.yq-go
            ];
          }
          ''
            mkdir -p $out
            ${lib.concatStrings (
              lib.mapAttrsToList (n: f: ''
                jq -c . ${f} > $out/${n}.json
              '') vmDashboards
            )}
            yq --output-format=json '[.items[].data | to_entries[]] | from_entries' \
              ${kubePrometheusDashboards} > all.json
            for d in ${lib.escapeShellArgs kubeDashboards}; do
              jq -r --arg k "$d.json" '.[$k] // error("no dashboard \($k)")' all.json \
                | jq -c --arg vm ${vmDatasourceType} '
                    walk(if type == "object" and .type? == "prometheus" then .type = $vm else . end)
                    | .templating.list |= map(
                        if .type == "datasource" and .query == "prometheus" then .query = $vm else . end)
                  ' > $out/$d.json
            done
          '';

      dashboard = crName: folder: extra: {
        apiVersion = "grafana.integreatly.org/v1beta1";
        kind = "GrafanaDashboard";
        metadata = {
          name = crName;
          inherit namespace;
          annotations = wave 1;
        };
        spec = {
          instanceSelector.matchLabels = instanceLabels;
          inherit folder;
          json = builtins.readFile "${dashboardDir}/${crName}.json";
        }
        // extra;
      };
      # VictoriaLogs' dashboards name their datasource as an import input.
      dsInput.datasources = [
        {
          inputName = "DS_PROMETHEUS";
          datasourceName = vmDatasourceName;
        }
      ];

      grafanaConfig = {
        server = {
          root_url = "https://${publicName}/";
          domain = publicName;
          # The operator sets this for Grafana 13 (gzip OOMs,
          # grafana/grafana#123017) only when spec.version is a version.
          enable_gzip = "false";
        };
        log.mode = "console";
        database = {
          type = "postgres";
          host = "grafana-db-rw:5432";
          name = "grafana";
          ssl_mode = "require";
          # user and password: GF_DATABASE_USER/PASSWORD, from grafana-db-app.
        };
        security = {
          cookie_secure = "true";
          disable_gravatar = "true";
        };
        users.allow_sign_up = "false";
        auth = {
          disable_login_form = "true";
          signout_redirect_url = "${wi.issuer}/protocol/openid-connect/logout?client_id=${clientId}";
        };
        "auth.anonymous".enabled = "false";
        "auth.generic_oauth" = {
          enabled = "true";
          name = "Keycloak";
          client_id = clientId;
          # client_secret: GF_AUTH_GENERIC_OAUTH_CLIENT_SECRET (Kyverno's copy).
          scopes = "openid profile email";
          auth_url = "${wi.issuer}/protocol/openid-connect/auth";
          token_url = "${wi.serviceUrl}/realms/${wi.realm}/protocol/openid-connect/token";
          api_url = "${wi.serviceUrl}/realms/${wi.realm}/protocol/openid-connect/userinfo";
          use_pkce = "true";
          use_refresh_token = "true";
          allow_sign_up = "true";
          auto_login = "true";
          login_attribute_path = "preferred_username";
          name_attribute_path = "name";
          email_attribute_path = "email";
          # The operator's account and nobody else (see the header).
          role_attribute_path = "sub == '${keys.operatorKeycloakSub}' && 'GrafanaAdmin' || ''";
          role_attribute_strict = "true";
          allow_assign_grafana_admin = "true";
          skip_org_role_sync = "false";
        };
        # VMAlert alerts (./alerting.nix); the UI is on only to browse its
        # Alertmanager (see the header).
        unified_alerting = {
          enabled = "true";
          execute_alerts = "false";
        };
        plugins = {
          preinstall_disabled = "true";
          plugin_admin_enabled = "false";
        };
        analytics = {
          reporting_enabled = "false";
          check_for_updates = "false";
          check_for_plugin_updates = "false";
          feedback_links_enabled = "false";
        };
        news.news_feed_enabled = "false";
        snapshots.external_enabled = "false";
        public_dashboards.enabled = "false";
      };

      secretEnv = envName: secret: key: optional: {
        name = envName;
        valueFrom.secretKeyRef = {
          name = secret;
          inherit key optional;
        };
      };

      # Kyverno's background controller may read only this one Secret in
      # `keycloak`, and write it here (as ./projects.nix).
      kyvernoSubject = [
        {
          kind = "ServiceAccount";
          name = "kyverno-background-controller";
          namespace = "kyverno";
        }
      ];
      kyvernoObjects = [
        {
          apiVersion = "rbac.authorization.k8s.io/v1";
          kind = "Role";
          metadata = {
            name = "kyverno-sync-grafana-oidc-src";
            namespace = wi.namespace;
            annotations = wave (-1);
          };
          rules = [
            {
              apiGroups = [ "" ];
              resources = [ "secrets" ];
              resourceNames = [ oidcSecretName ];
              verbs = [ "get" ];
            }
          ];
        }
        {
          apiVersion = "rbac.authorization.k8s.io/v1";
          kind = "RoleBinding";
          metadata = {
            name = "kyverno-sync-grafana-oidc-src";
            namespace = wi.namespace;
            annotations = wave (-1);
          };
          roleRef = {
            apiGroup = "rbac.authorization.k8s.io";
            kind = "Role";
            name = "kyverno-sync-grafana-oidc-src";
          };
          subjects = kyvernoSubject;
        }
        {
          apiVersion = "rbac.authorization.k8s.io/v1";
          kind = "Role";
          metadata = {
            name = "kyverno-sync-grafana-oidc-dst";
            inherit namespace;
            annotations = wave (-1);
          };
          rules = [
            {
              apiGroups = [ "" ];
              resources = [ "secrets" ];
              resourceNames = [ oidcSecretName ];
              verbs = [
                "get"
                "update"
                "patch"
                "delete"
              ];
            }
            {
              apiGroups = [ "" ];
              resources = [ "secrets" ];
              verbs = [ "create" ];
            }
          ];
        }
        {
          apiVersion = "rbac.authorization.k8s.io/v1";
          kind = "RoleBinding";
          metadata = {
            name = "kyverno-sync-grafana-oidc-dst";
            inherit namespace;
            annotations = wave (-1);
          };
          roleRef = {
            apiGroup = "rbac.authorization.k8s.io";
            kind = "Role";
            name = "kyverno-sync-grafana-oidc-dst";
          };
          subjects = kyvernoSubject;
        }
        # After its RBAC: Kyverno checks it may generate when the policy is
        # created.
        {
          apiVersion = "policies.kyverno.io/v1";
          kind = "GeneratingPolicy";
          metadata = {
            name = "sync-grafana-oidc-secret";
            annotations = {
              "argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
            };
          };
          spec = {
            evaluation = {
              generateExisting.enabled = true;
              synchronize.enabled = true;
            };
            matchConstraints.resourceRules = [
              {
                apiGroups = [ "" ];
                apiVersions = [ "v1" ];
                operations = [
                  "CREATE"
                  "UPDATE"
                ];
                resources = [ "secrets" ];
                resourceNames = [ oidcSecretName ];
              }
            ];
            matchConditions = [
              {
                name = "only-keycloak-namespace";
                expression = "object.metadata.namespace == '${wi.namespace}'";
              }
            ];
            generate = [
              {
                expression = ''generator.Apply("${namespace}", [object])'';
              }
            ];
          };
        }
      ];

      databaseObjects = [
        {
          apiVersion = "postgresql.cnpg.io/v1";
          kind = "Cluster";
          metadata = {
            name = "grafana-db";
            inherit namespace;
          };
          spec = {
            instances = 3;
            imageName = postgresImage;
            # Grafana keeps its pool open; don't wait out the default 180 s
            # on a planned stop (attic-db's lesson, ./nix-cache.nix).
            smartShutdownTimeout = 15;
            bootstrap.initdb = {
              database = "grafana";
              owner = "grafana";
            };
            storage = {
              size = "5Gi";
              storageClass = "ceph-block";
            };
            # Nightly cold volume-snapshot backups (./_cnpg-backup.nix).
            backup = cnpgBackup.spec;
            resources = {
              requests = {
                cpu = "50m";
                memory = "256Mi";
              };
              limits.memory = "1Gi";
            };
          };
        }
        # 5432 only from Grafana and the instances; the instance manager
        # only from the CNPG operator and the instances; instance metrics
        # (9187) only from VMAgent (./_monitoring.nix).
        {
          apiVersion = "security.istio.io/v1";
          kind = "AuthorizationPolicy";
          metadata = {
            name = "grafana-db";
            inherit namespace;
          };
          spec = {
            selector.matchLabels."cnpg.io/cluster" = "grafana-db";
            action = "ALLOW";
            rules = [
              {
                from = [
                  {
                    source.principals = [
                      (principal namespace "${name}-sa")
                      (principal namespace "grafana-db")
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
                      (principal namespace "grafana-db")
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
          name = "grafana-db";
          inherit namespace;
        })
        (cnpgBackup.scheduledBackup {
          name = "grafana-db";
          inherit namespace;
          minute = 10;
        })
      ];

      # The Grafana CR names the image, a store path, which `yamls` can't
      # carry: it parses its strings through a file that may not refer to
      # one. So this object goes into nixidy's `objects` as it is, keeping
      # the reference, so the image is in the environment's closure and
      # the render pushes it to attic (./_nix-image.nix).
      grafanaCR = {
        apiVersion = "grafana.integreatly.org/v1beta1";
        kind = "Grafana";
        metadata = {
          inherit name namespace;
          labels = instanceLabels;
        };
        spec = {
          version = "nix:0${image}";
          config = grafanaConfig;
          serviceAccount.automountServiceAccountToken = false;
          # Only grafana-service, not the headless alerting Service the
          # operator also creates, gets this label for the scrape below.
          service.metadata.labels."app.kubernetes.io/name" = name;
          deployment.spec = {
            replicas = 2;
            template.spec = {
              topologySpreadConstraints = [
                {
                  maxSkew = 1;
                  topologyKey = "kubernetes.io/hostname";
                  whenUnsatisfiable = "ScheduleAnyway";
                  labelSelector.matchLabels.app = name;
                }
              ];
              containers = [
                {
                  name = "grafana";
                  env = [
                    (secretEnv "GF_DATABASE_USER" "grafana-db-app" "username" false)
                    (secretEnv "GF_DATABASE_PASSWORD" "grafana-db-app" "password" false)
                    # Optional: Grafana starts before Kyverno's copy
                    # exists, and the operator restarts it once it does.
                    (secretEnv "GF_AUTH_GENERIC_OAUTH_CLIENT_SECRET" oidcSecretName "clientSecret" true)
                  ];
                  resources = {
                    requests = {
                      cpu = "100m";
                      memory = "256Mi";
                    };
                    limits.memory = "1Gi";
                  };
                }
              ];
            };
          };
        };
      };

      serveObjects = [
        {
          apiVersion = "policy/v1";
          kind = "PodDisruptionBudget";
          metadata = {
            inherit name namespace;
          };
          spec = {
            minAvailable = 1;
            selector.matchLabels.app = name;
          };
        }

        # ── Datasources, at the in-cluster Services (./victoria-metrics.nix).
        {
          apiVersion = "grafana.integreatly.org/v1beta1";
          kind = "GrafanaDatasource";
          metadata = {
            name = "victoriametrics";
            inherit namespace;
            annotations = wave 1;
          };
          spec = {
            uid = "victoriametrics";
            instanceSelector.matchLabels = instanceLabels;
            datasource = {
              uid = "victoriametrics";
              name = vmDatasourceName;
              type = vmDatasourceType;
              access = "proxy";
              url = "http://vmsingle-${cluster.name}.${namespace}.svc:8428";
              isDefault = true;
              editable = false;
              # VMAgent's scrape interval.
              jsonData.timeInterval = "30s";
            };
          };
        }
        {
          apiVersion = "grafana.integreatly.org/v1beta1";
          kind = "GrafanaDatasource";
          metadata = {
            name = "victorialogs";
            inherit namespace;
            annotations = wave 1;
          };
          spec = {
            uid = "victorialogs";
            instanceSelector.matchLabels = instanceLabels;
            datasource = {
              uid = "victorialogs";
              name = "VictoriaLogs";
              type = vlDatasourceType;
              access = "proxy";
              url = "http://vlsingle-${cluster.name}.${namespace}.svc:9428";
              isDefault = false;
              editable = false;
            };
          };
        }

        {
          apiVersion = "grafana.integreatly.org/v1beta1";
          kind = "GrafanaDatasource";
          metadata = {
            name = "alertmanager";
            inherit namespace;
            annotations = wave 1;
          };
          spec = {
            uid = "alertmanager";
            instanceSelector.matchLabels = instanceLabels;
            datasource = {
              uid = "alertmanager";
              name = "Alertmanager";
              type = "alertmanager";
              access = "proxy";
              # The VMAlertmanager's Service (./alerting.nix).
              url = "http://vmalertmanager-${cluster.name}.${namespace}.svc:9093";
              isDefault = false;
              editable = false;
              jsonData = {
                implementation = "prometheus";
                handleGrafanaManagedAlerts = false;
              };
            };
          };
        }

        # Scrape Grafana and its operator.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "grafana";
            inherit namespace;
          };
          spec = {
            selector.matchLabels = {
              "app.kubernetes.io/managed-by" = "grafana-operator";
              "app.kubernetes.io/name" = name;
            };
            endpoints = [
              {
                port = "grafana";
                path = "/metrics";
                interval = "30s";
              }
            ];
          };
        }
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "grafana-operator";
            inherit namespace;
          };
          spec = {
            namespaceSelector.matchNames = [ operatorNamespace ];
            selector.matchLabels."app.kubernetes.io/name" = "grafana-operator";
            endpoints = [
              {
                port = "metrics";
                path = "/metrics";
                interval = "30s";
              }
            ];
          };
        }

        # After the Grafana CR: Argo counts a route whose backend Service is
        # missing as failed (./keycloak.nix).
        {
          apiVersion = "gateway.networking.k8s.io/v1";
          kind = "HTTPRoute";
          metadata = {
            inherit name namespace;
            annotations = wave 1;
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
              {
                backendRefs = [
                  {
                    name = "${name}-service";
                    port = 3000;
                  }
                ];
              }
            ];
          };
        }
      ]
      ++ [
        (dashboard "victoriametrics" "VictoriaMetrics" { })
        (dashboard "vmagent" "VictoriaMetrics" { })
        (dashboard "victoriametrics-operator" "VictoriaMetrics" { })
        (dashboard "victorialogs" "VictoriaMetrics" dsInput)
        (dashboard "vlagent" "VictoriaMetrics" dsInput)
      ]
      ++ map (d: dashboard d "Kubernetes" { }) kubeDashboards;
    in
    {
      # Confidential, PKCE; Kyverno clones its generated Secret into
      # `monitoring` (above).
      shamrock.keycloak.webClients.${clientId} = {
        name = "Grafana";
        redirectUris = [ "https://${publicName}/login/generic_oauth" ];
        public = false;
        pkce = true;
      };

      applications.grafana-operator = {
        namespace = operatorNamespace;
        createNamespace = true;
        # In the Istio ambient mesh (./istio.nix): it calls Grafana's API.
        resources.namespaces.${operatorNamespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";
        syncPolicy = {
          # The CRDs are too large for client-side apply.
          syncOptions.serverSideApply = true;
          inherit retry;
        };
        yamls = map (o: builtins.toJSON (patchOperator o)) operatorObjects;
      };

      applications.grafana = {
        inherit namespace;
        # The namespace is victoria-metrics-operator's.
        syncPolicy = {
          # Dashboards past client-side apply's annotation limit.
          syncOptions.serverSideApply = true;
          # The kinds come from the grafana-operator app.
          inherit retry;
        };
        yamls = map builtins.toJSON (kyvernoObjects ++ databaseObjects ++ serveObjects);
        objects = [ grafanaCR ];
      };
    };

  # ── Cloudflare: the public name on the hellebore tunnel, behind Access
  # (operator policy). Included by greennet, like every cluster app's.
  den.aspects.grafana-public.cloudflare =
    let
      keycloak = "\${cloudflare_zero_trust_access_identity_provider.idp_keycloak.id}";
    in
    {
      resource.cloudflare_dns_record.shamrock_systems_grafana_cname = {
        zone_id = cloudflare.zones."shamrock.systems";
        name = publicName;
        type = "CNAME";
        content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      resource.cloudflare_zero_trust_access_application.grafana = {
        account_id = cloudflare.account;
        name = "Grafana";
        type = "self_hosted";
        domain = publicName;
        session_duration = "24h";
        allowed_idps = [ keycloak ];
        auto_redirect_to_identity = true;
        policies = [
          {
            id = "\${cloudflare_zero_trust_access_policy.operator.id}";
            precedence = 1;
          }
        ];
      };
    };
}
