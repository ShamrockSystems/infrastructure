# Who administers a cluster, bound through RBAC, never system:masters, so
# access can be revoked by deleting a binding:
#
#   kubeadm:cluster-admins   the node-local admin.conf kubeadm writes
#   shamrock:cluster-admins  people (`just k8s kubeconfig`)
#   shamrock:agents-admin    the coding agents in herdr, for a while: a
#                            client certificate of 30 minutes or so that the
#                            operator mints on hawthorn (`just k8s
#                            agent-grant`), like the Tier 2 SSH grants;
#                            break-glass since ./grants.nix, whose
#                            ServiceAccount grants/agents-admin is the
#                            usual way (bound there, day-2)
#
# and who only reads:
#
#   shamrock:agents          the coding agents' standing kubeconfig
#                            (`just k8s agent-kubeconfig`, valid a year)
#
# Why herdr lost standing cluster-admin (B3 of the OpenBao work, 2026-12-16):
# everything OpenBao protects is inside cluster-admin's reach (a privileged
# pod on a hellebore is root there, and that node's TPM unseals its share
# for it; or exec into an OpenBao pod), so the GitHub App key moving from
# herdr into OpenBao (openbao-github.nix) protected nothing from herdr while
# herdr held cluster-admin. The same went for attic: exec into atticd mints
# a push token.
#
# `agents-read` reads everything except what hands out access:
#   - Secrets: none. RBAC can't subtract, so this lists what it grants
#     instead of `*`.
#   - Subresources: a wildcard resource matches subresources too, so core
#     resources are named (no pods/exec, pods/attach, pods/portforward,
#     pods/proxy, services/proxy, nodes/proxy, serviceaccounts/token), and
#     the aggregated APIs are left out: subresources.kubevirt.io (a VM's
#     console and VNC are a `get` there), subresources.template.kubevirt.io
#     and upload.cdi.kubevirt.io. metrics.k8s.io is aggregated too, but only
#     metrics.
#   - Other groups are listed by name (taken from the live cluster on
#     2026-12-16), whole: their subresources are only status and scale. A
#     new CRD group is unreadable until it is added here.
#   - CRDs whose fields could hold secrets inline (KeycloakRealmImport,
#     KeycloakRealmUser passwords, KeycloakClient secrets, VM cloud-init
#     user data, GrafanaDatasource secureJsonData) held none on
#     2026-12-16; keep secrets in Secrets.
# pods/log stays: logs are most of what agents debug with.
#
# The bootstrap unit itself uses super-admin.conf (system:masters), since it
# has to work before these bindings exist.
{ lib, ... }:
let
  admins = [
    "kubeadm:cluster-admins"
    "shamrock:cluster-admins"
    "shamrock:agents-admin"
  ];
  read = [
    "get"
    "list"
    "watch"
  ];
  coreReadable = [
    "configmaps"
    "endpoints"
    "events"
    "limitranges"
    "namespaces"
    "nodes"
    "persistentvolumeclaims"
    "persistentvolumes"
    "pods"
    "pods/log"
    "pods/status"
    "podtemplates"
    "replicationcontrollers"
    "resourcequotas"
    "serviceaccounts"
    "services"
  ];
  groupsReadable = [
    # Kubernetes
    "admissionregistration.k8s.io"
    "apiextensions.k8s.io"
    "apiregistration.k8s.io"
    "apps"
    "autoscaling"
    "batch"
    "certificates.k8s.io"
    "coordination.k8s.io"
    "discovery.k8s.io"
    "events.k8s.io"
    "flowcontrol.apiserver.k8s.io"
    "metrics.k8s.io"
    "networking.k8s.io"
    "node.k8s.io"
    "policy"
    "rbac.authorization.k8s.io"
    "resource.k8s.io"
    "scheduling.k8s.io"
    "storage.k8s.io"
    "snapshot.storage.k8s.io"
    "groupsnapshot.storage.k8s.io"
    "gateway.networking.k8s.io"
    "gateway.networking.x-k8s.io"
    # Cilium, Istio
    "cilium.io"
    "networking.istio.io"
    "security.istio.io"
    "telemetry.istio.io"
    "extensions.istio.io"
    # Argo CD, cert-manager, CloudNativePG, Keycloak (both operators)
    "argoproj.io"
    "cert-manager.io"
    "acme.cert-manager.io"
    "postgresql.cnpg.io"
    "k8s.keycloak.org"
    "v1.edp.epam.com"
    # VictoriaMetrics monitoring (operator CRDs and prometheus-operator CRDs)
    "operator.victoriametrics.com"
    "monitoring.coreos.com"
    # grafana-operator
    "grafana.integreatly.org"
    # Rook/Ceph
    "ceph.rook.io"
    "csi.ceph.io"
    "objectbucket.io"
    # Kyverno
    "kyverno.io"
    "policies.kyverno.io"
    "reports.kyverno.io"
    "wgpolicyk8s.io"
    # KubeVirt, CDI (not their aggregated subresource APIs, above)
    "kubevirt.io"
    "backup.kubevirt.io"
    "clone.kubevirt.io"
    "export.kubevirt.io"
    "instancetype.kubevirt.io"
    "migrations.kubevirt.io"
    "plugin.kubevirt.io"
    "pool.kubevirt.io"
    "snapshot.kubevirt.io"
    "template.kubevirt.io"
    "cdi.kubevirt.io"
    "forklift.cdi.kubevirt.io"
  ];
  bind = group: role: {
    roleRef = {
      apiGroup = "rbac.authorization.k8s.io";
      kind = "ClusterRole";
      name = role;
    };
    subjects = [
      {
        apiGroup = "rbac.authorization.k8s.io";
        kind = "Group";
        name = group;
      }
    ];
  };
  name = lib.replaceStrings [ ":" ] [ "-" ];
in
{
  den.aspects.rbac.k8s-bootstrap.applications.rbac = {
    bootstrapWave = 0;
    resources = {
      clusterRoles.shamrock-agents-read.rules = [
        {
          apiGroups = [ "" ];
          resources = coreReadable;
          verbs = read;
        }
        {
          apiGroups = groupsReadable;
          resources = [ "*" ];
          verbs = read;
        }
      ];
      clusterRoleBindings =
        lib.listToAttrs (map (group: lib.nameValuePair (name group) (bind group "cluster-admin")) admins)
        // {
          # Not `shamrock-agents`: that one bound the group to cluster-admin
          # until 2026-12-16, roleRef can't change, and the bootstrap unit
          # deletes it (../node/bootstrap.nix, `retired`).
          shamrock-agents-read = bind "shamrock:agents" "shamrock-agents-read";
        };
    };
  };
}
