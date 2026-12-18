# KubeVirt: virtual machines as Kubernetes objects, scheduled onto the
# hellebores' KVM (SVM is on and kvm-amd loaded on every node; all three are
# the same Ryzen 9 5900XT, so VMs migrate between them with no CPU-model
# compromise). Two day-2 applications:
#
#   kubevirt  virt-operator from the release's kubevirt-operator.yaml, the
#             KubeVirt object it installs everything else from (virt-api,
#             virt-controller, the virt-handler DaemonSet), and the
#             admission policy that gives VMs Keycloak workload identity.
#   cdi       the Containerized Data Importer, the same way: cdi-operator
#             and its CDI object. It fills VM disks (DataVolumes) from
#             HTTP, registries, uploads (`virtctl image-upload`) and clones.
#
# Upstream ships no Helm chart: the operator manifests are taken as
# published, and everything else is the operators' own work, which Argo does
# not track (their CRDs too: virt-operator installs VirtualMachine and the
# rest itself). The KubeVirt and CDI objects, their CRDs and namespaces carry
# Prune=false,Delete=false: deleting the KubeVirt object is an uninstall,
# and both are set to refuse one while any VM or DataVolume exists.
#
# ── Decisions ────────────────────────────────────────────────────────────
#
# Networking: the pod network only, through Cilium, with masquerade binding
# (the VM is NATed to its pod's addresses, both families: the guest is
# 10.0.2.2 and fd10:0:2::2; IPv6 set statically in the guest, see
# ../../aspects/kubevirt-guest.nix), which can live-migrate; bridge on
# the pod network cannot and is refused. VMs are reached through Services
# (a load-balancer address announced over BGP, or an HTTPRoute on the
# ingress Gateway). No Multus, so no secondary networks and no dedicated
# migration network: migrations run pod to pod over cluster40 (10G), which
# beats anything the spare 1G ports could offer (2026-12-04).
#
# Not in the Istio ambient mesh, neither these namespaces nor VM ones (yet):
# ambient captures traffic a pod originates, and a VM's arrives forwarded
# from its tap device through KubeVirt's NAT, a case ambient documents
# nowhere; migrations already run over KubeVirt's own mutual TLS.
#
# Storage: ceph-block for VM disks (RBD in Block mode, ReadWriteMany, which
# live migration needs; CDI knows Rook's provisioner and fills the
# StorageProfile itself), snapshots and clones through the default
# VolumeSnapshotClasses (./snapshot-controller.nix). Persistent EFI/TPM
# state goes to hellebore-fs: it must be ReadWriteMany *filesystem* to
# migrate, which RBD is not.
#
# Maintenance: evictionStrategy LiveMigrate, so draining a node for a
# reboot moves its VMs; a VM that cannot migrate (a ReadWriteOnce disk)
# blocks the drain rather than being shut down behind your back. KubeVirt
# upgrades move running VMs onto the new virt-launcher by live migration
# too. vmRolloutStrategy LiveUpdate: CPU and memory changes hotplug where
# the guest allows. Memory: the hellebores' Allocatable is honest
# (systemReserved, OSD requests; ./rook-ceph.nix, ../node/kubelet.nix), and
# a VM requests what it is given; keep a node's worth free cluster-wide so
# any one node can be drained.
#
# Feature gates: in 1.10 every Beta gate is on unless disabled, which
# includes ImageVolume (containerDisks as Kubernetes image volumes, through
# nix-snapshotter's image service; ../node/containerd.nix) and
# ContainerPathVolumes, which identity below needs; listed explicitly so a
# change of default cannot drop it.
#
# ── Monitoring (INFRA-13) ────────────────────────────────────────────────
#
# KubeVirt: the KubeVirt CR names the cluster's VMAgent ServiceAccount as
# monitorAccount (./_monitoring.nix, never a hard-coded cluster name) in
# monitorNamespace `monitoring`, and puts its ServiceMonitor there too
# (serviceMonitorNamespace). At install-strategy time virt-operator checks
# that the namespace and that ServiceAccount exist, then creates the
# `kubevirt-monitoring` Role/RoleBinding (discovery access; VMAgent already
# has cluster-wide equivalents), a ServiceMonitor `prometheus-kubevirt-rules`
# in `monitoring` selecting `prometheus.kubevirt.io=true` in `kubevirt` on
# port `metrics` (HTTPS, insecureSkipVerify: true, honorLabels: true), and
# the `prometheus-kubevirt-rules` PrometheusRule. In v1.10 the
# PrometheusRule always stays in the KubeVirt namespace ("kubevirt"):
# serviceMonitorNamespace only moves the ServiceMonitor. The VM operator
# converts them in place to VMServiceScrape (monitoring) and VMRule
# (kubevirt), so VMAgent's selectAllByDefault picks up both with no day-2
# duplicate objects. No NetworkPolicy or AuthorizationPolicy is needed:
# kubevirt is unmeshed and has none. If virt-operator ever stops creating
# its ServiceMonitor, the fallback is a day-2 VMPodScrape in `monitoring`
# on `prometheus.kubevirt.io=true` port `metrics` (remove one or the other to
# avoid duplicate targets).
#
# CDI 1.67 has no monitoring opt-out and its operator auto-creates, in `cdi`:
# ServiceMonitor `service-monitor-cdi` (HTTPS, insecureSkipVerify: true,
# authorization.credentials Secret `cdi-metrics-reader-token` key `token`),
# PrometheusRule `prometheus-cdi-rules`, Role/RoleBinding `cdi-monitoring` and
# the token Secret (a service-account-token for ServiceAccount
# `cdi-metrics-reader`, bound to ClusterRole `cdi-metrics-reader` granting
# GET /metrics). The VM operator converts them to VMServiceScrape
# `cdi/service-monitor-cdi` and VMRule `cdi/prometheus-cdi-rules`; it resolves
# the credentials Secret in the VMServiceScrape's namespace (cdi, where the
# Secret lives) and embeds the token into VMAgent's config. No repo object is
# added here, so nothing duplicates the operator's scrape; cdi is unmeshed
# with no policies.
#
# Dashboard: KubeVirt's control-plane dashboard from the kubevirt/monitoring
# repository (`dashboards/grafana/kubevirt-control-plane.json`, pinned at
# commit ec9f2bca, 2026-12-07) is a GrafanaDashboard `kubevirt-control-plane`
# in the Apps folder through ./_grafana-dashboard.nix. CDI ships no Grafana
# dashboard; its metrics and operator-created rules are still scraped/evaluated.
#
# ── Workload identity ────────────────────────────────────────────────────
#
# A VM gets the same Keycloak token a pod does (./_workload-identity.nix),
# at the same path inside the guest. KubeVirt's own serviceAccount volume is
# no use: it carries the API server's audience, which Keycloak rejects.
# Instead:
#
#   1. The VM names its ServiceAccount (spec.template.spec.serviceAccountName,
#      which sets the virt-launcher pod's without exposing the API token)
#      and carries the label in `identityLabel` on its template.
#   2. The MutatingAdmissionPolicy below (in-tree, GA in 1.36: no webhook to
#      run) adds wi.volume, the projected token with Keycloak's audience,
#      to that virt-launcher pod, mounted in its `compute` container at
#      wi.volumeMount's path.
#   3. The VM shares that path into the guest with a containerPath volume
#      and a virtiofs filesystem; the guest mounts it at the same path.
#      The kubelet rotates the token and virtiofs shows the new file;
#      ContainerPath volumes live-migrate (the target pod gets its own).
#
# No escalation: whoever can create a VM in a namespace can already create
# pods there that mount any of its ServiceAccounts' tokens.
#
# In the guest the token is root:107, mode 640 (107 is QEMU's group, the
# virt-launcher pod's fsGroup; virtiofs passes ids through), so a guest
# service reads it as root or with gid 107. Verified on 2026-12-04 with a
# Fedora guest: Keycloak's audience and the VM's ServiceAccount as subject,
# the kubelet's rotation visible in the guest seconds later, and after a
# live migration the guest reading the target pod's token.
#
# Also verified then: containerDisks through Kubernetes image volumes (the
# ImageVolume gate) via nix-snapshotter, and live migration over the pod
# network (a 2 GiB guest in 2 s, no gap in a once-a-second guest loop).
# And with its root disk a CDI import (a registry containerdisk, ~30 s)
# onto ceph-block, RWX Block: live migration with a 512 MiB checksum
# intact and writes working after (the RBD exclusive lock follows the VM),
# and a `kubectl drain` whose eviction virt-api turned into a migration.
#
# Versions: KubeVirt v1.10.0 (2026-11-18, built against Kubernetes 1.36),
# CDI v1.67.0 (2026-12-03). virtctl follows the server (../virtctl.nix).
{
  den.aspects.kubevirt.k8s =
    {
      cluster,
      lib,
      pkgs,
      ...
    }:
    let
      kubevirtVersion = "v1.10.0";
      cdiVersion = "v1.67.0";
      monitoring = import ./_monitoring.nix;
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };
      kubevirtDashboard = mkDashboard {
        name = "kubevirt-control-plane";
        folder = "Apps";
        url = "https://raw.githubusercontent.com/kubevirt/monitoring/ec9f2bca193d1a764d3b26bc6500e22b3cd29703/dashboards/grafana/kubevirt-control-plane.json";
        hash = "sha256-ETC1wpK2IYHU+93+ybfcoetO6oW/0ym6YhGoTC0FEzc=";
      };
      wi = import ./_workload-identity.nix;
      kt = import ./_kubernetes-token.nix;

      # The label a VM's template carries to get a Keycloak token.
      identityLabel = "shamrock.systems/keycloak-token";

      keep = {
        "argocd.argoproj.io/sync-options" = "Prune=false,Delete=false,SkipDryRunOnMissingResource=true";
      };
      keepObject = object: lib.recursiveUpdate object { metadata.annotations = keep; };

      # The operators' CRDs and namespaces are kept; their RBAC and
      # Deployments are ordinary.
      kept = [
        "CustomResourceDefinition"
        "Namespace"
      ];

      # Two corrections to the published manifests, each so Argo and an
      # operator agree on an object instead of undoing each other's work:
      #
      #   - virt-operator requires a node labelled
      #     node-role.kubernetes.io/control-plane (or master). Every
      #     hellebore runs the control plane, as systemd units, and none
      #     carries a role label (the kubelet may not set node-role.* on
      #     itself), so both replicas stayed Pending (2026-12-04). The
      #     requirement is dropped; the preferences stay.
      #   - cdi-operator removes v1alpha1 from its own CRD once no object is
      #     stored at it (its log: "Old version not in CDI CRD
      #     status.storedVersion, removing also from CRD spec"), which left
      #     the app OutOfSync for good. The CRD is rendered as the operator
      #     leaves it: v1beta1, identical to the published one.
      fixup =
        o:
        if o.kind == "Deployment" && o.metadata.name == "virt-operator" then
          lib.updateManyAttrsByPath [
            {
              path = [
                "spec"
                "template"
                "spec"
                "affinity"
                "nodeAffinity"
              ];
              update = a: removeAttrs a [ "requiredDuringSchedulingIgnoredDuringExecution" ];
            }
          ] o
        else if o.kind == "CustomResourceDefinition" && o.metadata.name == "cdis.cdi.kubevirt.io" then
          lib.updateManyAttrsByPath [
            {
              path = [
                "spec"
                "versions"
              ];
              update = lib.filter (v: v.name != "v1alpha1");
            }
          ] o
        else
          o;

      objectsOf =
        name: file:
        map (o: fixup (if lib.elem o.kind kept then keepObject o else o)) (
          lib.importJSON (
            pkgs.runCommand "${name}.json" { nativeBuildInputs = [ pkgs.yq-go ]; } ''
              yq eval-all --output-format=json '[select(. != null)]' ${file} > $out
            ''
          )
        );

      kubevirtOperator = objectsOf "kubevirt-operator-${kubevirtVersion}" (
        pkgs.fetchurl {
          url = "https://github.com/kubevirt/kubevirt/releases/download/${kubevirtVersion}/kubevirt-operator.yaml";
          hash = "sha256-rTbr+KqyBsU44XRumsKVy3rEc0idwnuZpiJaF5Fem/I=";
        }
      );

      cdiOperator = objectsOf "cdi-operator-${cdiVersion}" (
        pkgs.fetchurl {
          url = "https://github.com/kubevirt/containerized-data-importer/releases/download/${cdiVersion}/cdi-operator.yaml";
          hash = "sha256-nyGqGm/Kn6T0qlf0Hlx2LwOb1lZFIG+8IPaR/yOuhwM=";
        }
      );

      kubevirt = {
        apiVersion = "kubevirt.io/v1";
        kind = "KubeVirt";
        metadata = {
          name = "kubevirt";
          namespace = "kubevirt";
          annotations = keep;
        };
        spec = {
          uninstallStrategy = "BlockUninstallIfWorkloadsExist";
          imagePullPolicy = "IfNotPresent";
          certificateRotateStrategy = { };
          workloadUpdateStrategy.workloadUpdateMethods = [ "LiveMigrate" ];
          # Monitoring (see the header): the cluster's VMAgent account and
          # namespace, derived from the cluster entity via _monitoring.nix.
          monitorNamespace = monitoring.namespace;
          monitorAccount = monitoring.vmagentServiceAccount cluster;
          serviceMonitorNamespace = monitoring.namespace;
          # Any (Linux) node for virt-api, virt-controller and the
          # install-strategy job. With no infra placement, virt-operator
          # gives them the same control-plane requirement as its own
          # Deployment (see `fixup`; placement.go,
          # RequireControlPlanePreferNonWorker), and the strategy job sat
          # Pending, so nothing was installed (2026-12-04). Any placement
          # given here replaces that default whole.
          infra.nodePlacement.nodeSelector."kubernetes.io/os" = "linux";
          configuration = {
            developerConfiguration.featureGates = [ "ContainerPathVolumes" ];
            evictionStrategy = "LiveMigrate";
            vmRolloutStrategy = "LiveUpdate";
            vmStateStorageClass = "hellebore-fs";
            network = {
              defaultNetworkInterface = "masquerade";
              permitBridgeInterfaceOnPodNetwork = false;
            };
          };
        };
      };

      cdi = {
        apiVersion = "cdi.kubevirt.io/v1beta1";
        kind = "CDI";
        metadata = {
          name = "cdi";
          annotations = keep;
        };
        spec = {
          uninstallStrategy = "BlockUninstallIfWorkloadsExist";
          imagePullPolicy = "IfNotPresent";
          # Imports convert through scratch space; RBD is the fast one.
          config.scratchSpaceStorageClass = "ceph-block";
        };
      };

      # The token mutations, built from ./_workload-identity.nix and
      # ./_kubernetes-token.nix so a VM's token is exactly what they say.
      celString = builtins.toJSON;
      # Two mutations each: a projected volume's `sources` is an atomic
      # list, which an ApplyConfiguration may not write ("may not mutate
      # atomic arrays, maps or structs: .spec.volumes[0].projected.sources",
      # 2026-12-04), so the volume goes in whole by JSON patch; the mount
      # merges into the `compute` container by name.
      sourceType = "Object.spec.volumes.projected.sources";
      tokenSource =
        t:
        "${sourceType}{ serviceAccountToken: ${sourceType}.serviceAccountToken{ "
        + lib.optionalString (t ? audience) "audience: ${celString t.audience}, "
        + "expirationSeconds: ${toString t.expirationSeconds}, path: ${celString t.path} } }";
      caSource =
        ca:
        "${sourceType}{ configMap: ${sourceType}.configMap{ name: ${celString ca.configMap}, "
        + "items: [${sourceType}.configMap.items{ key: ${celString ca.key}, path: ${celString ca.path} }] } }";

      # A MutatingAdmissionPolicy and its binding: add `volume` (name and CEL
      # sources) to virt-launcher pods carrying `label`, and mount it in
      # their `compute` container.
      tokenPolicy =
        {
          name,
          label,
          volumeName,
          sources,
          mount,
        }:
        [
          {
            apiVersion = "admissionregistration.k8s.io/v1";
            kind = "MutatingAdmissionPolicy";
            metadata.name = name;
            spec = {
              matchConstraints = {
                resourceRules = [
                  {
                    apiGroups = [ "" ];
                    apiVersions = [ "v1" ];
                    operations = [ "CREATE" ];
                    resources = [ "pods" ];
                  }
                ];
                objectSelector.matchLabels = {
                  "kubevirt.io" = "virt-launcher";
                  ${label} = "true";
                };
              };
              matchConditions = [
                {
                  name = "not-yet-mounted";
                  # A virt-launcher pod always has volumes, so "-" can append.
                  expression = "has(object.spec.volumes) && !object.spec.volumes.exists(v, v.name == ${celString volumeName})";
                }
              ];
              # A VM that asked for a token does not start without one.
              failurePolicy = "Fail";
              # KubeVirt's own pod webhook wires containerPath volumes to the
              # mounts it finds; let either run again after the other.
              reinvocationPolicy = "IfNeeded";
              mutations = [
                {
                  patchType = "JSONPatch";
                  jsonPatch.expression = ''
                    [
                      JSONPatch{
                        op: "add",
                        path: "/spec/volumes/-",
                        value: Object.spec.volumes{
                          name: ${celString volumeName},
                          projected: Object.spec.volumes.projected{
                            sources: [${lib.concatStringsSep ", " sources}]
                          }
                        }
                      }
                    ]
                  '';
                }
                {
                  patchType = "ApplyConfiguration";
                  applyConfiguration.expression = ''
                    Object{
                      spec: Object.spec{
                        containers: [Object.spec.containers{
                          name: "compute",
                          volumeMounts: [Object.spec.containers.volumeMounts{
                            name: ${celString mount.name},
                            mountPath: ${celString mount.mountPath},
                            readOnly: true
                          }]
                        }]
                      }
                    }
                  '';
                }
              ];
            };
          }
          {
            apiVersion = "admissionregistration.k8s.io/v1";
            kind = "MutatingAdmissionPolicyBinding";
            metadata.name = name;
            spec.policyName = name;
          }
        ];

      identityPolicies = tokenPolicy {
        name = "kubevirt-keycloak-token";
        label = identityLabel;
        volumeName = wi.volume.name;
        sources = [ (tokenSource (lib.head wi.volume.projected.sources).serviceAccountToken) ];
        mount = wi.volumeMount;
      };

      # The Kubernetes API token (./_kubernetes-token.nix): the API server's
      # own audience, and the cluster's CA beside it.
      kubernetesTokenPolicies = tokenPolicy {
        name = "kubevirt-kubernetes-token";
        inherit (kt) label;
        volumeName = kt.volume.name;
        sources = [
          (tokenSource kt.token)
          (caSource kt.ca)
        ];
        mount = kt.volumeMount;
      };

      # Each object is a kind its own application's CRD brings; the first
      # sync fails it until the CRD is served, and the retry lands it.
      syncPolicy = {
        syncOptions.serverSideApply = true;
        retry = {
          limit = 10;
          backoff = {
            duration = "30s";
            factor = 2;
            maxDuration = "10m";
          };
        };
      };
    in
    {
      applications.kubevirt = {
        namespace = "kubevirt";
        inherit syncPolicy;
        yamls = map builtins.toJSON (
          kubevirtOperator
          ++ [
            kubevirt
            kubevirtDashboard
          ]
          ++ identityPolicies
          ++ kubernetesTokenPolicies
        );
      };

      applications.cdi = {
        namespace = "cdi";
        inherit syncPolicy;
        yamls = map builtins.toJSON (cdiOperator ++ [ cdi ]);
      };
    };
}
