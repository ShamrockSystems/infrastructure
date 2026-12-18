# Storage

- **Storage**: Rook v1.21 / Ceph Tentacle (`modules/kubernetes/apps/rook-ceph.nix`),
  day-2 through Argo CD. One OSD per HGST disk, 18 in all, listed by WWN as
  `hellebore.osdDisks` in `modules/hosts.nix`. Host networking with Ceph's public and
  cluster networks both on `shamrock-storage` (`addressRanges`), msgr2 only,
  no Multus (Cilium OSS still has no multi-homing, cilium/cilium#20129).
  Each node's mons use its storage address because kubernetes-bootstrap
  annotates the Node with `network.rook.io/mon-ip`. Pod-network clients of
  Ceph are masqueraded (iptables) to the node's `storage50` address. Failure
  domain is the host. StorageClasses: `ceph-block` (RBD, replicated 3,
  default), `ceph-block-ec` (RBD on EC 2+1), `hellebore-fs` (CephFS on EC
  2+1), `shamrock-bucket` (OBCs). VolumeSnapshotClasses `ceph-rbd` and
  `ceph-cephfs`, each its driver's default, served by the CSI snapshot
  controller (`modules/kubernetes/apps/snapshot-controller.nix`, whose
  CRDs Argo never prunes). OSD pods request 2 GiB, which is also their
  `osd_memory_target` (Ceph takes it from the request), and the kubelets
  set `systemReserved` (4 GiB, 2 CPUs) for the control plane and
  containerd, so Allocatable is what pods can really have. CephFS `dandelion` (EC 2+1) is for
  dandelion0, as `client.dandelion` limited to `/volumes/dandelion`, which it
  automounts at `/ceph` over its USB NIC on `shamrock-storage`
  (`modules/aspects/services/cephfs-dandelion.nix`; the key is
  `ceph/dandelion-key` in `secrets/hosts/dandelion0.yaml`). If `/ceph`
  hangs, check that NIC first: it has wedged once, and that file's header
  has the recovery (a USB port power cycle). The
  `shamrock` object store (RGW, EC 2+1 data) is
  `https://s3.shamrock.systems` (`ipam ... loadBalancers.addresses.s3.name`)
  at a fixed load-balancer address, which greennet's RPZ answers with from
  inside; from outside it is the `hellebore` tunnel through the Istio
  Gateway (HTTPRoute `rgw-shamrock`), with Cloudflare set never to cache it
  and to block RGW's `/admin` API (`rook-ceph-public` in `rook-ceph.nix`).
  Path-style only from outside, and request bodies are capped at 100 MB
  (Cloudflare Free), so keep multipart parts under that. It was
  `s3.hellebore.shamrock.systems` until 2026-12-03; that name no longer
  answers. Its certificate comes from cert-manager
  (`modules/kubernetes/apps/cert-manager.nix`, Let's Encrypt DNS-01 with the
  API certificate's Cloudflare token), and an hourly CronJob restarts any
  RGW pod still serving the old certificate after a renewal (RGW reads it
  only at start). Keys the kernel uses (CSI, `client.dandelion`) are pinned
  to the AES cipher: Tentacle makes new keys AES256K, which the kernel reads
  only from Linux 7.0 (`kernelKeys` in `rook-ceph.nix`). Toolbox:
  `kubectl -n rook-ceph exec deploy/rook-ceph-tools -- ceph -s`. Monitoring:
  the `rook-ceph` chart's `monitoring.enabled = true` adds the
  `rook-ceph-monitoring` Role/RoleBinding for ServiceMonitors (the CSI
  ServiceMonitor stays off: no `csi-metrics` Service exists), and
  `CephCluster.spec.monitoring.enabled = true` (with the default
  `metricsDisabled: false`) makes Rook v1.21.3 create the `rook-ceph-mgr`
  (`http-metrics` 9283) and `rook-ceph-exporter`
  (`ceph-exporter-http-metrics` 9926) ServiceMonitors in `rook-ceph`, which
  the VM operator converts to VMServiceScrapes for VMAgent. Rook v1.21.3
  creates no PrometheusRules (they moved to the `rook-ceph-cluster` chart
  in v1.9); the upstream v1.21.3 `localrules.yaml` is pinned as the VMRule
  `monitoring/rook-ceph`. Rook's three example dashboards (`Ceph Cluster`,
  `Ceph OSD Single`, `Ceph Pools`) are pinned as GrafanaDashboards
  `rook-ceph-cluster`, `rook-ceph-osd` and `rook-ceph-pools` in the Apps folder.

## Hazards

- **Ceph's network is fixed for good.** Rook does not support changing
  `network` (provider, address ranges) once the CephCluster exists, and the
  mons keep the address they were created with. Don't touch it, the
  `network.rook.io/mon-ip` annotations, or the storage addresses in IPAM
  without a plan for replacing mons one at a time.

- **Ceph data is one delete away.** Removing a pool, filesystem, object
  store or the CephCluster from the aspect does not delete it (Argo
  `Prune=false,Delete=false`), but deleting the object by hand, or setting
  a cleanupPolicy, wipes it. Ask first; disks are chosen by WWN, never sdX.

- **A hellebore node down leaves Ceph's EC pools without redundancy.** EC
  2+1 across three hosts runs at min_size 2 (k): the EC StorageClasses,
  both CephFS file pools and RGW's data keep taking writes on two chunks
  until the node is back, and a disk lost in that window loses them. (min_size
  3 would stall them instead, but then no OSD is ever ok-to-stop and Rook's
  rolling OSD updates hang.) Before a planned reboot, `ceph osd set noout`
  (unset after), keep the window short, and reboot one node at a time,
  waiting for `HEALTH_OK` in between.
