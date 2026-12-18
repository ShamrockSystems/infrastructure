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
#   - with `kubernetesApi`, the same ServiceAccount, and the label and
#     containerPath volume that put a 10-minute Kubernetes API token for it
#     and the cluster's CA in the guest (./_kubernetes-token.nix). RBAC for
#     the account lives with the app that needs it.
#
# The VirtualMachine carries Prune=false,Delete=false: its DataVolume is the
# host's disk, owned by the VM, and deleting the VM deletes the disk. Taking a
# VM out of hosts.nix therefore leaves it running; delete it by hand when
# that is what is meant.
#
# By default nothing is published: a VM is reached through the API server
# (`virtctl port-forward`), which is all vm-switch needs. Three optional
# parts of the `kubevirt` attr add what a longer-lived VM needs (first used
# by herdr, tried on vm-canary first, 2026-12-05):
#
#   dataDisks.<disk> = { size; mountPoint; };
#       A blank DataVolume `<vm>-<disk>` on ceph-block (RBD Block RWX, so
#       it live-migrates like the root disk), attached with serial <disk>.
#       The guest (../../aspects/kubevirt-guest.nix) finds it as
#       /dev/disk/by-id/virtio-<disk>, formats it ext4 the first time
#       (systemd-makefs) and grows it when the PVC grows. Data that
#       outlives a re-imaged root disk goes here. virtio-blk serials are
#       at most 20 bytes, so disk names are short. Adding a disk to a
#       running VM needs a restart (`virtctl restart`), then a vm-switch to
#       mount it; removing one from the attr leaves the DataVolume.
#
#   services.<name> = { tcp = [ ports ]; udp = [ ]; address = null; type = "LoadBalancer"; };
#       A dual-stack LoadBalancer Service `<vm>-<name>` selecting the VM's
#       pod. Masquerade forwards every port to the guest, so the Service
#       is what decides which are published. `address` names an entry in
#       ipam ... loadBalancers.addresses for a fixed address (Cilium LB
#       IPAM); null takes the next free one. Load balancers are announced
#       over BGP, and home and WARP reach them. `type = "ClusterIP"` keeps
#       it inside the cluster, for a VM published only through the ingress
#       Gateway by an HTTPRoute (nixbot).
#
#   network = { internet; monitoring; egress; ingress; };
#       A CiliumNetworkPolicy on the VM's pod, which is where the guest's
#       traffic appears: the masquerade NAT runs inside the pod's network
#       namespace, so Cilium sees the pod, not the guest. Without it a VM
#       can reach anything a pod can, which (pods being masqueraded to
#       their node) includes the rack. With it, egress is denied except:
#         - the cluster's DNS, always;
#         - `internet = true`: public IPv4 and IPv6, every private, CGNAT,
#           link-local and ULA range excepted;
#         - `nixCache = true`: the cluster's attic cache (./nix-cache.nix),
#           and RGW on the nodes, where attic redirects NAR downloads;
#           the guest (../../aspects/kubevirt-guest.nix) then substitutes
#           from the cache. The ports are in ./_nix-cache-client.nix.
#         - `monitoring = true`: the host telemetry ingest VMAuth
#           (./victoria-metrics.nix): its pod labels in namespace
#           `monitoring` on its container port 8427 (what Cilium sees after
#           translating the load balancer's port 80 to the pod). The guest
#           includes `monitoring-agent`, which pushes metrics (and journal,
#           unless disabled) there.
#         - `egress`, a list of `{ cidr; tcp ? [ ]; udp ? [ ]; }` (outside
#           the cluster), `{ namespace; labels ? { }; tcp ? [ ]; udp ? [ ]; }`
#           (pods in the cluster, also when reached through their Service or load
#           balancer address: Cilium applies policy after translating the
#           service address to a pod, so a CIDR rule for a load balancer
#           would never match) or `{ nodes = true; tcp ? [ ]; udp ? [ ]; }`
#           (the cluster's nodes, and so host-networked pods such as RGW:
#           Cilium gives node addresses the `host` and `remote-node`
#           identities, which a CIDR rule doesn't select; a remote node's
#           IPv4 address is identity 7, kube-apiserver plus remote-node,
#           which the `remote-node` entity still matches, checked in
#           cilium-dbg's ipcache 2026-12-06). Empty port lists mean every
#           port.
#       `ingress = { tcp = [ ]; udp = [ ]; }` admits only those ports, from
#       anywhere; leaving it out leaves ingress open. `virtctl port-forward`
#       connects from the `virt-api` pods in namespace `kubevirt` to the pod
#       IP, so when `ingress` is set, TCP 22 from `virt-api` is always added
#       so `vm-host-key` and `vm-switch` are never cut off (observed on
#       nixbot, 2026-12-06).
{
  config,
  keys,
  lib,
  ...
}:
let
  denHosts = config.den.hosts.x86_64-linux;
  nixCache = import ./_nix-cache-client.nix { inherit keys; };
  monitoring = import ./_monitoring.nix;
  identityLabel = "shamrock.systems/keycloak-token";
  # The guest mounts this virtiofs tag (../../aspects/kubevirt-guest.nix).
  identityTag = "keycloak-token";
  wi = import ./_workload-identity.nix;
  kt = import ./_kubernetes-token.nix;

  # Not the internet: RFC 1918, CGNAT, loopback, link-local, and the
  # multicast and reserved space; ULA, link-local and multicast for IPv6.
  privateV4 = [
    "0.0.0.0/8"
    "10.0.0.0/8"
    "100.64.0.0/10"
    "127.0.0.0/8"
    "169.254.0.0/16"
    "172.16.0.0/12"
    "192.168.0.0/16"
    "224.0.0.0/3"
  ];
  privateV6 = [
    "fc00::/7"
    "fe80::/10"
    "ff00::/8"
  ];

  toPorts =
    r:
    let
      ports =
        map (p: {
          port = toString p;
          protocol = "TCP";
        }) (r.tcp or [ ])
        ++ map (p: {
          port = toString p;
          protocol = "UDP";
        }) (r.udp or [ ]);
    in
    lib.optionalAttrs (ports != [ ]) { toPorts = [ { inherit ports; } ]; };

  vmSelector = name: { matchLabels."kubevirt.io/vm" = name; };
in
{
  den.aspects.kubevirt-vms.k8s =
    { cluster, ... }:
    let
      vms = lib.filterAttrs (_: h: h ? kubevirt && h.kubevirt.cluster == cluster.name) denHosts;
      identityOf = vm: vm.kubevirt.identity or false;
      kubernetesApiOf = vm: vm.kubevirt.kubernetesApi or false;
      # Either token needs the VM's own ServiceAccount.
      serviceAccountOf = vm: identityOf vm || kubernetesApiOf vm;
      namespaces = lib.unique (lib.mapAttrsToList (_: vm: vm.kubevirt.namespace) vms);

      virtualMachine =
        name: vm:
        let
          kv = vm.kubevirt;
          identity = identityOf vm;
          kubernetesApi = kubernetesApiOf vm;
          dataDisks = lib.mapAttrs (
            disk: d:
            lib.throwIf (
              lib.stringLength disk > 20
            ) "${name}: data disk name '${disk}' is longer than a virtio-blk serial (20 bytes)" d
          ) (kv.dataDisks or { });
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
            ]
            ++ lib.mapAttrsToList (disk: d: {
              metadata.name = "${name}-${disk}";
              spec = {
                source.blank = { };
                storage = {
                  storageClassName = "ceph-block";
                  resources.requests.storage = d.size;
                };
              };
            }) dataDisks;
            template = {
              metadata.labels = {
                "kubevirt.io/vm" = name;
              }
              // lib.optionalAttrs identity { ${identityLabel} = "true"; }
              // lib.optionalAttrs kubernetesApi { ${kt.label} = "true"; };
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
                    ]
                    ++ lib.mapAttrsToList (disk: _: {
                      name = disk;
                      serial = disk;
                      disk.bus = "virtio";
                    }) dataDisks;
                    interfaces = [
                      {
                        name = "default";
                        masquerade = { };
                      }
                    ];
                    filesystems =
                      lib.optional identity {
                        name = identityTag;
                        virtiofs = { };
                      }
                      ++ lib.optional kubernetesApi {
                        name = kt.tag;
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
                ++ lib.mapAttrsToList (disk: _: {
                  name = disk;
                  dataVolume.name = "${name}-${disk}";
                }) dataDisks
                ++ lib.optional identity {
                  name = identityTag;
                  containerPath.path = wi.volumeMount.mountPath;
                }
                ++ lib.optional kubernetesApi {
                  name = kt.tag;
                  containerPath.path = kt.volumeMount.mountPath;
                };
              }
              // lib.optionalAttrs (serviceAccountOf vm) { serviceAccountName = name; };
            };
          };
        };

      service =
        vmName: vm: svc: s:
        let
          type = s.type or "LoadBalancer";
          address = if s.address or null == null then null else cluster.loadBalancers.addresses.${s.address};
          ports =
            map (p: {
              name = "tcp-${toString p}";
              port = p;
              protocol = "TCP";
            }) (s.tcp or [ ])
            ++ map (p: {
              name = "udp-${toString p}";
              port = p;
              protocol = "UDP";
            }) (s.udp or [ ]);
        in
        {
          apiVersion = "v1";
          kind = "Service";
          metadata = {
            name = "${vmName}-${svc}";
            inherit (vm.kubevirt) namespace;
          }
          // lib.optionalAttrs (address != null && type == "LoadBalancer") {
            annotations."lbipam.cilium.io/ips" = "${address.ipv4},${address.ipv6}";
          };
          spec = {
            inherit type;
            ipFamilyPolicy = "RequireDualStack";
            ipFamilies = [
              "IPv4"
              "IPv6"
            ];
            selector."kubevirt.io/vm" = vmName;
            inherit ports;
          };
        };

      policy =
        vmName: vm:
        let
          net = vm.kubevirt.network;
          dns = {
            toEndpoints = [
              {
                matchLabels = {
                  "k8s:io.kubernetes.pod.namespace" = "kube-system";
                  "k8s-app" = "kube-dns";
                };
              }
            ];
            toPorts = [
              {
                ports = [
                  {
                    port = "53";
                    protocol = "ANY";
                  }
                ];
              }
            ];
          };
          internet = {
            toCIDRSet = [
              {
                cidr = "0.0.0.0/0";
                except = privateV4;
              }
              {
                cidr = "::/0";
                except = privateV6;
              }
            ];
          };
          rule =
            r:
            (
              if r ? cidr then
                { toCIDR = [ r.cidr ]; }
              else if r.nodes or false then
                {
                  toEntities = [
                    "host"
                    "remote-node"
                  ];
                }
              else
                {
                  toEndpoints = [
                    {
                      matchLabels = {
                        "k8s:io.kubernetes.pod.namespace" = r.namespace;
                      }
                      // (r.labels or { });
                    }
                  ];
                }
            )
            // toPorts r;
          cacheRules = lib.optionals (net.nixCache or false) [
            {
              namespace = "nix-cache";
              tcp = [ nixCache.ports.attic ];
            }
            {
              nodes = true;
              tcp = [ nixCache.ports.objectStore ];
            }
          ];
          monitoringRules = lib.optionals (net.monitoring or false) [
            {
              namespace = monitoring.namespace;
              labels = monitoring.ingestLabels;
              tcp = [ monitoring.ingestPort ];
            }
          ];
          ingress = net.ingress or null;
        in
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumNetworkPolicy";
          metadata = {
            name = "${vmName}-network";
            inherit (vm.kubevirt) namespace;
          };
          spec = {
            description = "What the ${vmName} VM may reach (modules/kubernetes/apps/kubevirt-vms.nix)";
            endpointSelector = vmSelector vmName;
            egress = [
              dns
            ]
            ++ lib.optional (net.internet or false) internet
            ++ map rule (cacheRules ++ monitoringRules ++ net.egress or [ ]);
          }
          // lib.optionalAttrs (ingress != null) {
            ingress = [
              ({ fromEntities = [ "all" ]; } // toPorts ingress)
              # virtctl port-forward connects from the virt-api pods in kubevirt.
              (
                {
                  fromEndpoints = [
                    {
                      matchLabels = {
                        "k8s:io.kubernetes.pod.namespace" = "kubevirt";
                        "kubevirt.io" = "virt-api";
                      };
                    }
                  ];
                }
                // toPorts { tcp = [ 22 ]; }
              )
            ];
          };
        };

      services = lib.concatLists (
        lib.mapAttrsToList (
          vmName: vm: lib.mapAttrsToList (service vmName vm) (vm.kubevirt.services or { })
        ) vms
      );
      policies = lib.mapAttrsToList policy (lib.filterAttrs (_: vm: vm.kubevirt ? network) vms);

      # The agents' read-only kubeconfig (./rbac.nix) leaves out KubeVirt's
      # subresource API, console included, but Tier 0 SSH to a VM (agent-ro)
      # runs over `virtctl port-forward`, a `get` on the VMI's portforward
      # subresource. So that, and only for this VM: every VM herdr pins a
      # host key for (the same test as ../../hosts/herdr/herdr.nix). It
      # reaches any port of the guest, but the guest still decides who logs
      # in; with `network.ingress` set, the policy admits only TCP 22 from
      # virt-api anyway.
      agentPortForward = lib.filterAttrs (name: _: keys.hostKeys ? ${name}) vms;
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
          }) (lib.filterAttrs (_: serviceAccountOf) vms);
          roles = lib.mapAttrs' (
            name: vm:
            lib.nameValuePair "agent-portforward-${name}" {
              metadata.namespace = vm.kubevirt.namespace;
              rules = [
                {
                  apiGroups = [ "subresources.kubevirt.io" ];
                  resources = [ "virtualmachineinstances/portforward" ];
                  resourceNames = [ name ];
                  verbs = [ "get" ];
                }
              ];
            }
          ) agentPortForward;
          roleBindings = lib.mapAttrs' (
            name: vm:
            lib.nameValuePair "agent-portforward-${name}" {
              metadata.namespace = vm.kubevirt.namespace;
              roleRef = {
                apiGroup = "rbac.authorization.k8s.io";
                kind = "Role";
                name = "agent-portforward-${name}";
              };
              subjects = [
                {
                  apiGroup = "rbac.authorization.k8s.io";
                  kind = "Group";
                  name = "shamrock:agents";
                }
              ];
            }
          ) agentPortForward;
        };
        yamls = map builtins.toJSON (lib.mapAttrsToList virtualMachine vms ++ services ++ policies);
      };
    };
}
