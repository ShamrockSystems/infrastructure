# Argo CD: what deploys everything that is not the bootstrap floor.
#
# Argo itself is bootstrap (k8s-bootstrap), applied by every node like Cilium
# and CoreDNS, so it comes back on its own after a rebuild and never depends
# on itself to exist. It manages only the `k8s` environment: nixidy renders
# that into the `manifests` branch of this repository (`just k8s render`), one
# directory per cluster, with an Argo CD Application per app under
# `<cluster>/apps/`. The root Application here (`apps`) syncs that directory,
# so adding an app to the cluster's aspect and rendering is the whole deploy.
#
# The floor (RBAC, Cilium, CoreDNS, BGP, Istio, Argo) is never an Argo Application:
# the two would fight over fields, and a broken Argo could then take the
# network down with it.
#
# Access: no SSO (dex off), and the UI and API are not published. From an
# admin kubeconfig,
#   kubectl -n argocd port-forward svc/argocd-server 8080:80
#   kubectl -n argocd get secret argocd-initial-admin-secret \
#     -o jsonpath='{.data.password}' | base64 -d
# and open http://localhost:8080. Port 80 and http, not 443 and https: the
# server runs with `server.insecure` since the webhook's TLS ends at the
# Gateway (see the HTTPRoute below).
#
# The one public path is the GitHub webhook. `argocd-public` (which greennet
# includes) publishes `argocd.shamrock.systems` on the cluster's tunnel with an
# Access bypass for `/api/webhook` alone, and the HTTPRoute here routes that one
# path. So a merge to main reaches Argo in about a second instead of at the end
# of the three-minute poll. Point the repository webhook at exactly
#   https://argocd.shamrock.systems/api/webhook
# content type `application/json`, events: pushes. GitHub signs every delivery
# (`X-Hub-Signature-256`), and once the secret below is in Argo verifies that
# signature and refuses anything that is not a correctly signed delivery. Even
# unsigned, the worst a payload can make Argo do is re-read a repository it
# already re-reads every three minutes (that is why Argo treats the endpoint as
# safe to leave unauthenticated); the difference here is only that strangers can
# knock, so the signature is on and the route is one path.
#
# The secret: `argocd/webhook-secret` in the cluster's secrets file, from sops
# into `argocd-secret`'s `webhook.github.secret` key (../node/bootstrap.nix),
# off until shamrock.kubernetes.argocd.webhookSecret is on. Delivered that way,
# not as the chart's `configs.secret.githubSecret`, because that value is
# base64'd into the rendered manifest: the plaintext would land in the store and
# on the `manifests` branch.
#
# The repository is public. Argo still reads it with the read-only SSH deploy
# key kept from when it was private (target
# `git@github.com:ShamrockSystems/infrastructure.git`, ../clusters.nix); the
# nodes turn it into Argo's repository Secret from sops, once
# shamrock.kubernetes.argocd.repoKey is on (../node/bootstrap.nix).
#
# Monitoring: Argo's four component metrics listeners are enabled
# (`controller`, `server`, `repoServer`, `applicationSet`), each behind its
# own chart metrics Service in `argocd`. The chart's own ServiceMonitors stay
# off: Argo is bootstrap and applies before the day-2 prometheus-operator
# CRDs exist (the chart also gates them on `.Capabilities.APIVersions.Has`),
# so the matching VMServiceScrapes live in ./monitoring-apps.nix instead.
# Redis metrics are skipped: they require the chart's redis-exporter sidecar
# (`redis.exporter.enabled`) on the single Redis pod, an extra container,
# image and probes for a cache whose client-side request metrics already come
# from the Argo components.
#
# Version: chart 10.20.12 (appVersion v3.6.6), running Argo CD v3.6.7 through
# global.image.tag (2026-12-20): 3.6.7 fixes two critical repo-server
# command-execution advisories (GHSA-32j2-vqvw-hj3m, GHSA-43vj-mr2c-f2gw)
# and no chart ships it yet. Drop the tag override once a chart's appVersion
# reaches it. 3.6.6's Helm 4.3.3 refuses external JSON-schema $refs; Argo
# renders no Helm here (directory sources on `manifests`), so it is moot.
{
  cloudflare,
  lib,
  secrets,
  ...
}:
let
  monitoring = import ./_monitoring.nix;
  version = "10.20.12";
  argocdVersion = "v3.6.7";
  namespace = "argocd";
  publicName = "argocd.shamrock.systems";
  webhookPath = "/api/webhook";
in
{
  den.aspects.argocd = {
    k8s-bootstrap =
      { config, pkgs, ... }:
      {
        # Its own wave: kubectl applies a directory in file-name order, so in
        # one app the ConfigMaps would land before the Namespace they are in.
        applications.argocd-namespace = {
          namespace = "argocd";
          bootstrapWave = 35;
          # In the Istio ambient mesh (./istio.nix).
          resources.namespaces.argocd.metadata.labels."istio.io/dataplane-mode" = "ambient";
        };

        applications.argocd = {
          namespace = "argocd";
          bootstrapWave = 40;
          helm.releases.argocd = {
            chart = pkgs.fetchurl {
              url = "https://github.com/argoproj/argo-helm/releases/download/argo-cd-${version}/argo-cd-${version}.tgz";
              hash = "sha256-+X2zrOdw9eE3oh/g+qpLW4SSdpkcQGLB6IrOi2wUfSI=";
            };
            values = {
              global.image.tag = argocdVersion;
              # No SSO until there is an IdP for the cluster to trust.
              dex.enabled = false;
              notifications.enabled = false;

              # Plain HTTP on the server's port. `argocd` serves TLS itself by
              # default, with a certificate it generates in memory at every
              # start, and an HTTPRoute does not originate TLS to a backend: in
              # ambient the gateway would put plaintext on a TLS listener and
              # the webhook would 503 (the Service's port 80 and 443 are both
              # the one container port, so its name promises nothing). Argo's
              # own gateway guidance is to turn its TLS off and end it at the
              # proxy; `server.insecure` changes TLS only, never auth. Nothing
              # is exposed by it here: TLS ends at Cloudflare, and the
              # gateway -> pod hop rides the mesh's HBONE mTLS (./istio.nix).
              configs.params."server.insecure" = "true";

              # The chart's component metrics Services (8082 controller,
              # 8083 server, 8084 repo-server, 8080 application-set) and their
              # listeners are always on in Argo itself; these toggles create
              # the Services. Scraped by the VMServiceScrapes in
              # ./monitoring-apps.nix. The chart's `serviceMonitor.enabled`
              # stays off: bootstrap runs before the prometheus-operator CRDs.
              controller.metrics.enabled = true;
              server.metrics.enabled = true;
              repoServer.metrics.enabled = true;
              applicationSet.metrics.enabled = true;

              # The chart's NetworkPolicies admit metrics from
              # `global.networkPolicy.metricsNamespaceSelector`, which defaults
              # to any namespace. Narrow it to the VMAgent's namespace
              # (`monitoring`, ./_monitoring.nix). `argocd-server`'s chart
              # policy is allow-all ingress and cannot be narrowed additively;
              # the explicit `allow-monitoring` policy below is belt-and-braces.
              global.networkPolicy.metricsNamespaceSelector.matchLabels."kubernetes.io/metadata.name" =
                monitoring.namespace;

              # Health for the official Keycloak operator's kinds, which Argo
              # has no built-in check for (./keycloak.nix). Its sync waves
              # depend on them: without a check a CR is healthy the moment it
              # exists, so edp would create the `shamrock` realm before the
              # KeycloakRealmImport that seeds its passkey policy had run.
              #
              # And for the KubeVirt and CDI operators' install objects
              # (./kubevirt.nix), which report the same phases and
              # conditions. Without a check they read Healthy while the
              # operator is still deploying, or has failed to.
              configs.cm =
                let
                  operatorHealth = ''
                    hs = { status = "Progressing", message = "Waiting for the operator" }
                    if obj.status == nil then
                      return hs
                    end
                    local available, progressing, degraded = false, false, nil
                    if obj.status.conditions ~= nil then
                      for _, c in ipairs(obj.status.conditions) do
                        if c.type == "Available" and c.status == "True" then
                          available = true
                        end
                        if c.type == "Progressing" and c.status == "True" then
                          progressing = true
                        end
                        if c.type == "Degraded" and c.status == "True" then
                          degraded = c.message
                        end
                      end
                    end
                    if obj.status.phase == "Error" or obj.status.phase == "Failed" then
                      return { status = "Degraded", message = degraded or obj.status.phase }
                    end
                    if degraded ~= nil and not progressing then
                      return { status = "Degraded", message = degraded }
                    end
                    if obj.status.phase == "Deployed" and available and not progressing then
                      return { status = "Healthy", message = "Deployed" }
                    end
                    if obj.status.phase ~= nil then
                      hs.message = obj.status.phase
                    end
                    return hs
                  '';
                in
                {
                  # The webhook endpoint is public and, per Argo's docs, has no
                  # rate limiting of its own. 10 MB is far past anything GitHub
                  # puts in a delivery of this repository and a fifth of Argo's
                  # default, so it bounds what one POST can make Argo parse.
                  "webhook.maxPayloadSizeMB" = "10";
                  "resource.customizations.health.kubevirt.io_KubeVirt" = operatorHealth;
                  "resource.customizations.health.cdi.kubevirt.io_CDI" = operatorHealth;
                  "resource.customizations.health.k8s.keycloak.org_Keycloak" = ''
                    hs = { status = "Progressing", message = "Waiting for Keycloak" }
                    if obj.status ~= nil and obj.status.conditions ~= nil then
                      for _, c in ipairs(obj.status.conditions) do
                        if c.type == "HasErrors" and c.status == "True" then
                          return { status = "Degraded", message = c.message }
                        end
                        if c.type == "Ready" and c.status == "True" then
                          hs.status = "Healthy"
                          hs.message = c.message
                        end
                      end
                    end
                    return hs
                  '';
                  "resource.customizations.health.k8s.keycloak.org_KeycloakRealmImport" = ''
                    hs = { status = "Progressing", message = "Waiting for the import" }
                    if obj.status ~= nil and obj.status.conditions ~= nil then
                      for _, c in ipairs(obj.status.conditions) do
                        if c.type == "HasErrors" and c.status == "True" then
                          return { status = "Degraded", message = c.message }
                        end
                        if c.type == "Done" and c.status == "True" then
                          hs.status = "Healthy"
                          hs.message = c.message
                        end
                      end
                    end
                    return hs
                  '';
                };
            };
            # The chart's redis-secret-init Job is a Helm hook, which Helm
            # deletes and recreates on every upgrade. Applied with kubectl it
            # would stay, and its pod template (immutable, and labelled with
            # the chart version) would make the first apply after a chart
            # bump fail forever. Have the cluster delete it once it has run;
            # the next apply recreates it, and it only creates the Redis
            # secret if that is missing.
            transformer = map (
              obj:
              if obj.kind == "Job" && obj.metadata.name == "argocd-redis-secret-init" then
                lib.recursiveUpdate obj { spec.ttlSecondsAfterFinished = 300; }
              else
                obj
            );
          };

          # The namespace is in the Istio ambient mesh (./istio.nix), where
          # every meshed connection arrives on ztunnel's HBONE port, 15008,
          # not the app's own port. The chart's NetworkPolicies allow only
          # the app ports, so Cilium dropped all of Argo's internal traffic
          # until this (2026-12-03: "transport: authentication handshake
          # failed ... connection reset by peer" to the repo-server). Policies
          # are additive; this one opens 15008 to every pod in the namespace,
          # and ztunnel accepts only mTLS from mesh identities there. Their
          # per-port, per-peer rules no longer bind meshed traffic, which is
          # Istio AuthorizationPolicy's job from here on.
          resources.networkPolicies.allow-hbone.spec = {
            podSelector = { };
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

          # Metrics scrapes from VMAgent in `monitoring` (./_monitoring.nix),
          # on the four component metrics ports enabled above. Built from the
          # same helper as every other app's metrics policy so the namespace
          # and ports cannot drift. In ambient the scrape actually arrives on
          # HBONE 15008 (allow-hbone above) and the chart's per-port policies
          # do not bind it; this is the explicit declaration that only the
          # monitoring namespace may reach these ports. Redis has no metrics
          # (its exporter sidecar stays off), so no 9121 here. Note that
          # argocd-server's chart policy allows all ingress and NetworkPolicies
          # are additive, so this cannot narrow the server's other ports.
          resources.networkPolicies.allow-monitoring.spec = {
            podSelector = { };
            policyTypes = [ "Ingress" ];
            ingress = [
              (monitoring.allowMonitoringIngress [
                8080
                8082
                8083
                8084
              ])
            ];
          };

          # The webhook's route, and the only path of argocd-server anyone
          # outside the cluster can reach.
          #
          # This route is the security boundary, not Argo: argocd-server has no
          # auth in this cluster (dex is off, and the admin's first password is
          # the `argocd-initial-admin-secret` Secret), so its UI, its gRPC API
          # and its `/api/v1/...` endpoints are all open to whatever can connect
          # to it. The chart's own NetworkPolicy for the server allows every
          # source, and NetworkPolicies cannot narrow what another policy
          # allows, so an in-cluster client can always reach the API. What is
          # new here is a path from outside, and it is exactly one:
          # `Exact`, so not `/api/webhook/anything`, not `/api/`, not the rest
          # of the server. The Gateway's HTTP listener has no other route for
          # this hostname (./istio.nix, ./cloudflared.nix: one catch-all tunnel
          # rule, routing by host is the Gateway's job), so every other path on
          # argocd.shamrock.systems gets the Gateway's own 404. Check that after
          # the first deploy: the first must be answered by Argo (its own 400 or
          # 403 for a request it will not accept), the other two must be the
          # Gateway's 404 and must not be Argo's UI or API:
          #   curl -so /dev/null -w '%{http_code}\n' \
          #     https://argocd.shamrock.systems/api/webhook
          #   curl -so /dev/null -w '%{http_code}\n' \
          #     https://argocd.shamrock.systems/api/version
          #   curl -so /dev/null -w '%{http_code}\n' \
          #     https://argocd.shamrock.systems/applications
          # and, from a pod inside the mesh, the same two paths on the Service do
          # answer: that difference is the whole point of the route.
          #
          # No new NetworkPolicy: the request arrives from the ingress Gateway,
          # both namespaces are in the ambient mesh, so it enters a pod on
          # ztunnel's HBONE port 15008, which `allow-hbone` above already opens
          # to every pod here (and ztunnel only accepts mTLS from mesh
          # identities). `allow-ambient-hostprobes` (./istio.nix) is cluster-wide
          # and about kubelet probes, so it is not what covers this.
          yamls = [
            (builtins.toJSON {
              apiVersion = "gateway.networking.k8s.io/v1";
              kind = "HTTPRoute";
              metadata = {
                name = "argocd-webhook";
                inherit namespace;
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
                    matches = [
                      {
                        path = {
                          type = "Exact";
                          value = webhookPath;
                        };
                      }
                    ];
                    # The chart's Service port 80, named http: it is the one
                    # the route can put plaintext HTTP on, now that the server
                    # runs with `server.insecure` (both its ports are the same
                    # container port).
                    backendRefs = [
                      {
                        name = "argocd-server";
                        port = 80;
                      }
                    ];
                  }
                ];
              };
            })
          ];
        };

        # The root of the app-of-apps: the directory of Application objects
        # nixidy generates for the `k8s` environment. Its own app, one wave
        # after Argo, because its kind is a CRD the chart above brings (the
        # unit waits for that CRD to be Established before this wave).
        applications.argocd-root = {
          namespace = "argocd";
          bootstrapWave = 45;
          resources.applications.${config.nixidy.appOfApps.name}.spec = {
            project = "default";
            source = {
              repoURL = config.nixidy.target.repository;
              targetRevision = config.nixidy.target.branch;
              path = lib.path.subpath.join [
                config.nixidy.target.rootPath
                "apps"
              ];
            };
            destination = {
              server = "https://kubernetes.default.svc";
              namespace = "argocd";
            };
            syncPolicy.automated = {
              prune = true;
              selfHeal = true;
            };
          };
        };
      };

    # Every day-2 app syncs on its own, prunes what it no longer declares, and
    # puts back what someone changed by hand. An app can opt out with
    # applications.<name>.syncPolicy.autoSync.
    k8s.nixidy.defaults.syncPolicy.autoSync = {
      enable = true;
      prune = true;
      selfHeal = true;
    };
  };

  # ── Hosts: every node (included by ../../aspects/hellebore-node.nix) writes
  # the webhook secret into the Secret Argo CD reads it from.
  #
  # `argocd-secret` is shared: argocd-server stores the key it signs sessions
  # with (`server.secretkey`) in the same object, at every start. So the entry
  # merges its one key rather than applying the Secret: a server-side apply owns
  # the whole `data` map and would delete that signing key, which invalidates
  # every Argo session and logs the admin out at the next node switch, and Argo
  # only writes a new one when its pod restarts (../node/bootstrap.nix, `merge`).
  #
  # Argo re-reads the Secret as it changes, so turning this on or rotating the
  # secret needs no restart. The value must be stored without a trailing
  # newline (a plain YAML string, not a `|` block): GitHub signs with the exact
  # bytes, so a stray newline is a signature mismatch forever.
  den.aspects.argocd-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
    in
    {
      options.shamrock.kubernetes.argocd.webhookSecret = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give Argo CD the GitHub webhook secret from sops (`argocd/webhook-secret` in the cluster's secrets file), for the signature check on /api/webhook. Turn on once the value is there.";
      };

      config = lib.mkIf cfg.argocd.webhookSecret {
        sops.secrets."argocd/webhook-secret" = {
          sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
        };

        shamrock.kubernetes.bootstrapSecrets."argocd/argocd-secret" = {
          merge = true;
          files."webhook.github.secret" = config.sops.secrets."argocd/webhook-secret".path;
        };
      };
    };

  # ── Cloudflare: the public name, on the hellebore tunnel (./cloudflared.nix),
  # behind Access with the operator policy except for the webhook path, which a
  # second, more specific Access application bypasses -- exactly nixbot's shape
  # (./nixbot.nix), and for the same reason: GitHub cannot log in, and both
  # services check the delivery's HMAC instead. Included by greennet, like every
  # cluster app's Cloudflare part.
  #
  # Only the path the HTTPRoute serves is public, and the bypass costs nothing
  # more: the base domain keeps the operator policy, and every path that is not
  # /api/webhook is a 404 at the Gateway anyway (./argocd.nix). Keeping the
  # base domain behind Access is what makes the bypass the only hole.
  den.aspects.argocd-public.cloudflare =
    let
      inherit (cloudflare) account;
      keycloak = "\${cloudflare_zero_trust_access_identity_provider.idp_keycloak.id}";
    in
    {
      resource.cloudflare_dns_record.shamrock_systems_argocd_cname = {
        zone_id = cloudflare.zones."shamrock.systems";
        name = publicName;
        type = "CNAME";
        content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
        proxied = true;
        ttl = 1;
      };

      resource.cloudflare_zero_trust_access_application.argocd = {
        account_id = account;
        name = "argocd";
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

      resource.cloudflare_zero_trust_access_policy.argocd_webhooks = {
        account_id = account;
        name = "argocd webhooks (GitHub)";
        decision = "bypass";
        include = [ { everyone = { }; } ];
      };

      resource.cloudflare_zero_trust_access_application.argocd_webhooks = {
        account_id = account;
        name = "argocd webhooks";
        type = "self_hosted";
        domain = "${publicName}${webhookPath}";
        policies = [
          {
            id = "\${cloudflare_zero_trust_access_policy.argocd_webhooks.id}";
            precedence = 1;
          }
        ];
      };
    };
}
