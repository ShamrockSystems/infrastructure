# The CSI snapshot controller (kubernetes-csi/external-snapshotter): the
# VolumeSnapshot and VolumeGroupSnapshot CRDs, and the controller that turns
# a VolumeSnapshot into a call on the driver's csi-snapshotter sidecar.
#
# Kubernetes ships the API types but not the CRDs or the controller; every
# CSI driver's snapshots go through this one. The drivers' halves are Rook's
# ceph-csi sidecars (snapshotPolicy in ./rook-ceph.nix), and the
# VolumeSnapshotClasses that name them are there too, beside the
# StorageClasses. First consumers: VM snapshots and CDI's snapshot clones
# for KubeVirt.
#
# The group snapshot CRDs come too: the controller's CSIVolumeGroupSnapshot
# feature is GA and on by default in v8.7, and it watches those kinds.
#
# Upstream ships no chart, only manifests. The CRDs and RBAC are taken as
# published; the Deployment is written here, from
# deploy/kubernetes/snapshot-controller/setup-snapshot-controller.yaml,
# because the published one at the v8.7.1 tag still pins the v8.6.0 image,
# and here it is one replica per node with a disruption budget.
#
# The CRDs carry Prune=false,Delete=false: removing this app must not take
# every VolumeSnapshot with it (with deletionPolicy Delete, deleting a
# snapshot's objects deletes the RBD/CephFS snapshot behind it).
#
# In kube-system, out of the mesh (istio-cni leaves kube-system alone): it
# talks only to the API server.
#
# Version: v8.7.1 (newest on 2026-12-04).
{
  den.aspects.snapshot-controller.k8s =
    {
      cluster,
      lib,
      pkgs,
      ...
    }:
    let
      version = "v8.7.1";
      namespace = "kube-system";
      multiNode = builtins.length cluster.nodes > 1;
      labels."app.kubernetes.io/name" = "snapshot-controller";

      upstream =
        path: hash:
        pkgs.fetchurl {
          url = "https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/${version}/${path}";
          inherit hash;
        };

      crds = [
        (upstream "client/config/crd/snapshot.storage.k8s.io_volumesnapshotclasses.yaml" "sha256-deZWWqwsDylJ7RPqiEu6o4jLe+V2tVi3Cc8RaOARgo0=")
        (upstream "client/config/crd/snapshot.storage.k8s.io_volumesnapshotcontents.yaml" "sha256-iVo8HnO2Dwag3rVm3RI9Ab3xsu/F1f9SMf+LvPQtr8c=")
        (upstream "client/config/crd/snapshot.storage.k8s.io_volumesnapshots.yaml" "sha256-sDIRbph/sdfZPOx9lCgzreudlcm9x+AMELKAwv5KbDM=")
        (upstream "client/config/crd/groupsnapshot.storage.k8s.io_volumegroupsnapshotclasses.yaml" "sha256-CsGyTGKOc/vjNSwhx5KXB0UyUqZAchhHJ6gtLzxC/FE=")
        (upstream "client/config/crd/groupsnapshot.storage.k8s.io_volumegroupsnapshotcontents.yaml" "sha256-3BSLl5jkqggKs+LcBoHgKe91yjGt/fls8KFOwwnqnHk=")
        (upstream "client/config/crd/groupsnapshot.storage.k8s.io_volumegroupsnapshots.yaml" "sha256-Wausy+noWmEYSEidpT2FXbSrYGiUsMTKsQmldLSpWxA=")
      ];
      rbac = upstream "deploy/kubernetes/snapshot-controller/rbac-snapshot-controller.yaml" "sha256-mcSsSAtslWO+DYVZninMe2iyWoLSULDniXJnJ1UejTg=";

      # Every document of the given files, as one JSON list.
      objects =
        files:
        lib.importJSON (
          pkgs.runCommand "snapshot-controller-${version}.json" { nativeBuildInputs = [ pkgs.yq-go ]; } ''
            yq eval-all --output-format=json '[select(. != null)]' ${lib.concatStringsSep " " files} > $out
          ''
        );

      keep =
        object:
        lib.recursiveUpdate object {
          metadata.annotations."argocd.argoproj.io/sync-options" = "Prune=false,Delete=false";
        };
    in
    {
      applications.snapshot-controller = {
        inherit namespace;
        # The CRDs are too big for client-side apply's last-applied
        # annotation.
        syncPolicy.syncOptions.serverSideApply = true;

        yamls = map builtins.toJSON (map keep (objects crds) ++ objects [ rbac ]);

        resources = {
          deployments.snapshot-controller.spec = {
            replicas = if multiNode then 2 else 1;
            selector.matchLabels = labels;
            minReadySeconds = 35;
            strategy = {
              type = "RollingUpdate";
              rollingUpdate = {
                maxSurge = 0;
                maxUnavailable = 1;
              };
            };
            template = {
              metadata.labels = labels;
              spec = {
                serviceAccountName = "snapshot-controller";
                priorityClassName = "system-cluster-critical";
                topologySpreadConstraints = [
                  {
                    maxSkew = 1;
                    topologyKey = "kubernetes.io/hostname";
                    whenUnsatisfiable = "DoNotSchedule";
                    labelSelector.matchLabels = labels;
                  }
                ];
                containers = [
                  {
                    name = "snapshot-controller";
                    image = "registry.k8s.io/sig-storage/snapshot-controller:${version}";
                    args = [
                      "--v=2"
                      "--leader-election=true"
                    ];
                    resources.requests = {
                      cpu = "10m";
                      memory = "32Mi";
                    };
                    securityContext = {
                      allowPrivilegeEscalation = false;
                      readOnlyRootFilesystem = true;
                      runAsNonRoot = true;
                      runAsUser = 65534;
                      capabilities.drop = [ "ALL" ];
                    };
                  }
                ];
              };
            };
          };

          podDisruptionBudgets = lib.mkIf multiNode {
            snapshot-controller.spec = {
              minAvailable = 1;
              selector.matchLabels = labels;
            };
          };
        };
      };
    };
}
