# The cluster's NixOS VMs: every den host with a `kubevirt` attr naming this
# cluster (../../hosts.nix; the guest side is ../../aspects/kubevirt-guest.nix)
# becomes, in one Argo application, `kubevirt-vms`:
#
#   - its namespace (out of the ambient mesh, see ./kubevirt.nix), shared by
#     whichever VMs name it;
#   - a VirtualMachine, running always, whose root disk is a DataVolume that
#     waits for an upload (`just k8s vm-install <vm>` builds the host's own
#     image and sends it), on ceph-block: RBD Block, ReadWriteMany, so it
#     live-migrates;
#   - with `identity`, a ServiceAccount named after the VM, the Keycloak
#     client bound to it (shamrock.keycloak.workloads, ./keycloak.nix), and
#     the label and containerPath volume that put its token in the guest
#     (./kubevirt.nix, "Workload identity").
#
# The VirtualMachine carries Prune=false,Delete=false: its DataVolume is the
# host's disk, owned by the VM, and deleting the VM deletes the disk. Taking a
# VM out of hosts.nix therefore leaves it running; delete it by hand when
# that is what is meant.
#
# Nothing is published: a VM is reached through the API server
# (`virtctl port-forward`), which is all vm-switch needs. A VM that serves
# something gets a Service next to it, like any app.
{ config, lib, ... }:
let
  denHosts = config.den.hosts.x86_64-linux;
  identityLabel = "shamrock.systems/keycloak-token";
  # The guest mounts this virtiofs tag (../../aspects/kubevirt-guest.nix).
  identityTag = "keycloak-token";
  wi = import ./_workload-identity.nix;
in
{
  den.aspects.kubevirt-vms.k8s =
    { cluster, ... }:
    let
      vms = lib.filterAttrs (_: h: h ? kubevirt && h.kubevirt.cluster == cluster.name) denHosts;
      identityOf = vm: vm.kubevirt.identity or false;
      namespaces = lib.unique (lib.mapAttrsToList (_: vm: vm.kubevirt.namespace) vms);

      virtualMachine =
        name: vm:
        let
          kv = vm.kubevirt;
          identity = identityOf vm;
        in
        {
          apiVersion = "kubevirt.io/v1";
          kind = "VirtualMachine";
          metadata = {
            inherit name;
            inherit (kv) namespace;
            annotations."argocd.argoproj.io/sync-options" =
              "Prune=false,Delete=false,SkipDryRunOnMissingResource=true";
          };
          spec = {
            runStrategy = "Always";
            dataVolumeTemplates = [
              {
                metadata.name = "${name}-root";
                spec = {
                  source.upload = { };
                  # The StorageProfile picks RWX Block for ceph-block.
                  storage = {
                    storageClassName = "ceph-block";
                    resources.requests.storage = kv.disk;
                  };
                };
              }
            ];
            template = {
              metadata.labels = {
                "kubevirt.io/vm" = name;
              }
              // lib.optionalAttrs identity { ${identityLabel} = "true"; };
              spec = {
                domain = {
                  cpu.cores = kv.cores;
                  memory.guest = kv.memory;
                  devices = {
                    disks = [
                      {
                        name = "root";
                        disk.bus = "virtio";
                      }
                    ];
                    interfaces = [
                      {
                        name = "default";
                        masquerade = { };
                      }
                    ];
                    filesystems = lib.optional identity {
                      name = identityTag;
                      virtiofs = { };
                    };
                  };
                };
                networks = [
                  {
                    name = "default";
                    pod = { };
                  }
                ];
                volumes = [
                  {
                    name = "root";
                    dataVolume.name = "${name}-root";
                  }
                ]
                ++ lib.optional identity {
                  name = identityTag;
                  containerPath.path = wi.volumeMount.mountPath;
                };
              }
              // lib.optionalAttrs identity { serviceAccountName = name; };
            };
          };
        };
    in
    {
      shamrock.keycloak.workloads = lib.mapAttrs (_: vm: {
        inherit (vm.kubevirt) namespace;
        serviceAccount = vm.hostName;
      }) (lib.filterAttrs (_: identityOf) vms);

      applications.kubevirt-vms = lib.mkIf (vms != { }) {
        namespace = lib.head namespaces;
        syncPolicy.syncOptions.serverSideApply = true;
        resources = {
          namespaces = lib.genAttrs namespaces (_: { });
          serviceAccounts = lib.mapAttrs (_: vm: {
            metadata.namespace = vm.kubevirt.namespace;
          }) (lib.filterAttrs (_: identityOf) vms);
        };
        yamls = lib.mapAttrsToList (name: vm: builtins.toJSON (virtualMachine name vm)) vms;
      };
    };
}
