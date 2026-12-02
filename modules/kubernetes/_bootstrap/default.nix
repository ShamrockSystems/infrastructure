# The cluster's bootstrap set: what a fresh control plane needs before anything
# else can run, as an ordered list of Kustomizations the kubernetes-bootstrap
# unit applies on every control-plane node (modules/aspects/kubernetes).
#
# Order matters only where a later set uses kinds an earlier one brings:
# cilium-bgp's kinds are CRDs the Cilium agent registers once running. The
# unit applies the list front to back and retries the whole thing until
# every set has applied, so a not-yet-there CRD just means another pass.
#
# Everything here is applied server-side under one field manager, and is
# safe to re-apply on every boot and every switch. Argo will take over the
# day-2 workloads; this set stays the floor it starts from.
{
  pkgs,
  lib,
  ipam,
  cluster,
  kubernetesVersion,
  nix-snapshotter,
}:
let
  inherit (import ./kustomize.nix { inherit pkgs lib; }) mkKustomization;

  service = ipam.networks.${cluster.networks.service};

  cilium = import ./cilium.nix {
    inherit
      pkgs
      lib
      cluster
      kubernetesVersion
      ;
    arista = {
      asn = ipam.asn.arista;
      ipv4 = service.gateway;
      ipv6 = service.ulaGateway;
    };
  };

  coredns = import ./coredns.nix {
    inherit
      pkgs
      lib
      cluster
      nix-snapshotter
      ;
    upstreams = [
      ipam.transit.greennet
      ipam.transit.ulaGreennet
    ];
  };

  clusterAdmins = group: {
    apiVersion = "rbac.authorization.k8s.io/v1";
    kind = "ClusterRoleBinding";
    metadata.name = lib.replaceStrings [ ":" ] [ "-" ] group;
    roleRef = {
      apiGroup = "rbac.authorization.k8s.io";
      kind = "ClusterRole";
      name = "cluster-admin";
    };
    subjects = [
      {
        apiGroup = "rbac.authorization.k8s.io";
        kind = "Group";
        name = group;
      }
    ];
  };

  # Administrators are bound through RBAC, never system:masters, so access
  # can be revoked by deleting a binding:
  #   kubeadm:cluster-admins  the node-local admin.conf kubeadm writes
  #   shamrock:cluster-admins people (`just k8s kubeconfig`)
  #   shamrock:agents         the coding agents in herdr
  #                           (`just k8s agent-kubeconfig`), separately so
  #                           they can be cut off alone
  # The bootstrap unit itself uses super-admin.conf (system:masters), since
  # it has to work before these bindings exist.
  rbac = mkKustomization {
    name = "rbac";
    resources = [
      (clusterAdmins "kubeadm:cluster-admins")
      (clusterAdmins "shamrock:cluster-admins")
      (clusterAdmins "shamrock:agents")
    ];
  };
in
{
  inherit (coredns) image;
  ciliumValues = cilium.values;

  # Applied in this order.
  kustomizations = [
    {
      name = "rbac";
      path = rbac;
    }
    {
      name = "cilium";
      path = cilium.cilium;
    }
    {
      name = "coredns";
      path = coredns.coredns;
    }
    {
      name = "cilium-bgp";
      path = cilium.cilium-bgp;
    }
  ];
}
