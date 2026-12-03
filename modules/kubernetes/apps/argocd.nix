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
# Access: no ingress yet, and no SSO (dex off). From an admin kubeconfig,
#   kubectl -n argocd port-forward svc/argocd-server 8080:443
#   kubectl -n argocd get secret argocd-initial-admin-secret \
#     -o jsonpath='{.data.password}' | base64 -d
#
# The repository is private. Argo reads it with a read-only deploy key that
# the nodes turn into Argo's repository Secret from sops, once
# shamrock.kubernetes.argocd.repoKey is on (../node/bootstrap.nix).
#
# Version: chart 10.20.2, Argo CD v3.6.3 (newest on 2026-12-02).
{ lib, ... }:
let
  version = "10.20.2";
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
              hash = "sha256-Z8FynGGQgEDBsXgH4hwjnlh7WydLYQ60bInsBHX1Es4=";
            };
            values = {
              # No SSO until there is an IdP for the cluster to trust.
              dex.enabled = false;
              notifications.enabled = false;

              # Health for the official Keycloak operator's kinds, which Argo
              # has no built-in check for (./keycloak.nix). Its sync waves
              # depend on them: without a check a CR is healthy the moment it
              # exists, so edp would create the `shamrock` realm before the
              # KeycloakRealmImport that seeds its passkey policy had run.
              configs.cm = {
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
}
