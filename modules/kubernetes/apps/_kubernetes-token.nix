# A KubeVirt VM's Kubernetes API token: a VM with `kubernetesApi = true`
# (its `kubevirt` attr in ../../hosts.nix) gets a short-lived token for its
# own ServiceAccount (named after the VM), as a pod would, and the
# cluster's CA, both in the guest at /run/kubernetes. What the account may
# do is whatever RBAC binds to it, next to the app that needs it (nixbot's
# deploys: ./nixbot.nix).
#
# Same path as the Keycloak token (./kubevirt.nix, "Workload identity"): a
# MutatingAdmissionPolicy adds this projected volume to the VM's
# virt-launcher pod, the VM shares it in by containerPath and virtiofs, the
# kubelet rotates it, and it follows live migrations. The difference is the
# audience: none, so it is the API server's own (what KubeVirt's
# serviceAccount volume carries, but that is a disk image written at boot,
# never rotated).
#
# Not KubeVirt's or the pod's automounted token either: those are valid for
# a year (the API server extends kubelet tokens of 3607 s for old clients),
# this one for 10 minutes. Nothing is stored anywhere: no secret in sops, no
# token Secret in the cluster.
#
#   let kt = import ./_kubernetes-token.nix; in ... kt.volume ... kt.label
rec {
  # The label a VM's template carries to get it.
  label = "shamrock.systems/kubernetes-token";
  # The virtiofs tag the guest mounts (../../aspects/kubevirt-guest.nix).
  tag = "kubernetes-token";
  # In the guest.
  guestDir = "/run/kubernetes";

  token = {
    expirationSeconds = 600;
    path = "token";
  };
  ca = {
    configMap = "kube-root-ca.crt";
    key = "ca.crt";
    path = "ca.crt";
  };

  volume = {
    name = "kubernetes-token";
    projected.sources = [
      { serviceAccountToken = token; }
      {
        configMap = {
          name = ca.configMap;
          items = [
            {
              inherit (ca) key path;
            }
          ];
        };
      }
    ];
  };
  volumeMount = {
    name = volume.name;
    mountPath = "/var/run/secrets/kubernetes-api";
    readOnly = true;
  };
}
