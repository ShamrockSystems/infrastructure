# A do-nothing day-2 app: a namespace and a ConfigMap, synced by Argo CD from
# the rendered `manifests` branch. It proves the loop (aspect -> nixidy ->
# `just k8s render` -> Argo) end to end, and is the first thing to look at
# when a real app does not appear: if `canary` is Synced and Healthy in
# `kubectl -n argocd get applications`, the problem is the app, not the path.
# Delete the ConfigMap by hand and Argo's self-heal puts it back.
{
  den.aspects.canary.k8s.applications.canary = {
    namespace = "canary";
    createNamespace = true;
    # In the Istio ambient mesh (./istio.nix), so the mesh has a workload to
    # show from the first sync.
    resources.namespaces.canary.metadata.labels."istio.io/dataplane-mode" = "ambient";
    resources.configMaps.canary.data.purpose =
      "Proves the Argo CD loop: see modules/kubernetes/apps/canary.nix.";
  };
}
