# Who administers a cluster, bound through RBAC, never system:masters, so
# access can be revoked by deleting a binding:
#
#   kubeadm:cluster-admins   the node-local admin.conf kubeadm writes
#   shamrock:cluster-admins  people (`just k8s kubeconfig`)
#   shamrock:agents          the coding agents in herdr
#                            (`just k8s agent-kubeconfig`), separately so they
#                            can be cut off alone
#
# The bootstrap unit itself uses super-admin.conf (system:masters), since it
# has to work before these bindings exist.
{ lib, ... }:
let
  groups = [
    "kubeadm:cluster-admins"
    "shamrock:cluster-admins"
    "shamrock:agents"
  ];
in
{
  den.aspects.rbac.k8s-bootstrap.applications.rbac = {
    bootstrapWave = 0;
    resources.clusterRoleBindings = lib.listToAttrs (
      map (group: {
        name = lib.replaceStrings [ ":" ] [ "-" ] group;
        value = {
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
      }) groups
    );
  };
}
