# A do-nothing day-2 app, synced by Argo CD from the rendered `manifests`
# branch. It proves three paths end to end:
#
#   - the Argo loop (aspect -> nixidy -> `just k8s render` -> Argo): the
#     first thing to look at when a real app does not appear. If `canary` is
#     Synced and Healthy in `kubectl -n argocd get applications`, the problem
#     is the app, not the path. Delete the ConfigMap by hand and Argo's
#     self-heal puts it back.
#   - public ingress (./cloudflared.nix): https://canary.shamrock.systems
#     goes Cloudflare -> the cluster's tunnel -> cloudflared -> the Istio
#     ingress Gateway -> this HTTPRoute -> a static page. If it answers, a
#     real app's public name failing is that app's route, not the path.
#   - workload identity (./keycloak.nix): the ServiceAccount
#     `workload-identity-probe` is bound to the Keycloak client
#     `canary-probe`, so a pod running as it can trade its projected token
#     for an access token (./_workload-identity.nix). Nothing runs as it
#     standing; start a pod by hand to check:
#       kubectl -n canary run wi-probe --rm -it --restart=Never \
#         --image=docker.io/curlimages/curl --overrides '<serviceAccountName,
#         plus the volume and mount from ./_workload-identity.nix>' -- sh
#
# The page is static-web-server (a Nix image) serving one file from the
# ConfigMap. It is public on purpose, with nothing behind it worth
# protecting: Access in front would make it test Access as well.
{ cloudflare, ... }:
let
  namespace = "canary";
  publicName = "canary.shamrock.systems";
  port = 8080;
in
{
  den.aspects.canary.k8s =
    { pkgs, nix-snapshotter, ... }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      image = buildNixImage {
        name = "static-web-server";
        config.entrypoint = [ "${pkgs.static-web-server}/bin/static-web-server" ];
      };

      labels.app = "canary";
    in
    {
      shamrock.keycloak.workloads.canary-probe = {
        inherit namespace;
        serviceAccount = "workload-identity-probe";
      };

      applications.canary = {
        inherit namespace;
        createNamespace = true;
        resources.serviceAccounts.workload-identity-probe.automountServiceAccountToken = false;
        # In the Istio ambient mesh (./istio.nix), so the mesh has a workload to
        # show from the first sync.
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

        resources.configMaps.canary.data = {
          purpose = "Proves the Argo CD loop and public ingress: see modules/kubernetes/apps/canary.nix.";
          "index.html" = ''
            <!doctype html>
            <title>canary</title>
            <p>hellebore: public ingress works.</p>
          '';
        };

        resources.deployments.canary.spec = {
          replicas = 1;
          selector.matchLabels = labels;
          template = {
            metadata.labels = labels;
            spec = {
              automountServiceAccountToken = false;
              securityContext = {
                runAsNonRoot = true;
                runAsUser = 65532;
                runAsGroup = 65532;
                seccompProfile.type = "RuntimeDefault";
              };
              containers = [
                {
                  name = "static-web-server";
                  image = "nix:0${image}";
                  imagePullPolicy = "IfNotPresent";
                  args = [
                    "--port"
                    (toString port)
                    "--root"
                    "/www"
                    "--health"
                    "true"
                  ];
                  ports = [
                    {
                      name = "http";
                      containerPort = port;
                      protocol = "TCP";
                    }
                  ];
                  readinessProbe.httpGet = {
                    path = "/health";
                    inherit port;
                  };
                  volumeMounts = [
                    {
                      name = "www";
                      mountPath = "/www";
                      readOnly = true;
                    }
                  ];
                  resources = {
                    requests = {
                      cpu = "5m";
                      memory = "16Mi";
                    };
                    limits.memory = "64Mi";
                  };
                  securityContext = {
                    allowPrivilegeEscalation = false;
                    capabilities.drop = [ "ALL" ];
                    readOnlyRootFilesystem = true;
                  };
                }
              ];
              volumes = [
                {
                  name = "www";
                  configMap = {
                    name = "canary";
                    items = [
                      {
                        key = "index.html";
                        path = "index.html";
                      }
                    ];
                  };
                }
              ];
            };
          };
        };

        resources.services.canary.spec = {
          selector = labels;
          ports = [
            {
              name = "http";
              port = 80;
              targetPort = "http";
            }
          ];
        };

        yamls = [
          (builtins.toJSON {
            apiVersion = "gateway.networking.k8s.io/v1";
            kind = "HTTPRoute";
            metadata = {
              name = "canary";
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
                  backendRefs = [
                    {
                      name = "canary";
                      port = 80;
                    }
                  ];
                }
              ];
            };
          })
        ];
      };
    };

  # ── Cloudflare: the public name, on the hellebore tunnel (./cloudflared.nix).
  # Included by greennet, like every cluster app's Cloudflare and DNS parts.
  den.aspects.canary-public.cloudflare.resource.cloudflare_dns_record.shamrock_systems_canary_cname =
    {
      zone_id = cloudflare.zones."shamrock.systems";
      name = publicName;
      type = "CNAME";
      content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
      proxied = true;
      ttl = 1;
    };
}
