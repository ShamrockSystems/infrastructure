# hellebore2 -- rack compute node 2 (U9-U11), the third hellebore node.
# Same hardware as hellebore0 and hellebore1 apart from the GPU SKU; the
# shared disk and network config is ./hellebore-node.nix, and the MACs and
# NVMe id it uses are in ../hosts.nix. Addressed .22 (and ::22) on every
# network from IPAM.
#
#   trunk0     X540-AT2 port 1   1a:4b:24:aa:f6:bc  Et19  VLANs 30 + 40, both tagged
#     internet30                                          VLAN 30  shamrock-internet  MTU 1500
#     cluster40                                           VLAN 40  shamrock-cluster   MTU 9000
#   storage50  X540-AT2 port 0   1a:4b:24:aa:f6:bb  Et22  VLAN 50  shamrock-storage   MTU 9000
#   enp6s0     r8169 onboard 1G  10:ff:e0:c3:a3:76  Et3   spare, unconfigured (Et3 in VLAN 30)
#
# Port pairing confirmed from the live ISO on 2026-12-02 by LLDP (tcpdump on
# each port, before the Arista had any config for them): port 1 hears
# Ethernet19, port 0 Ethernet22, the 1G Ethernet3 -- the same crossover as
# the other two.
#
# Also seen from the live ISO, deliberately not configured:
#   - enp2s0f0u7 (48:da:35:6d:7c:e5, rndis_host): the NanoKVM PCIe's USB
#     gadget NIC (its Ethernet side is nanokvm-hellebore2 on shamrock-mgmt).
#     Left unmanaged, as on the others.
#   - The SAS3008 HBA and its six HGST 2 TB SAS disks, for Rook/Ceph later.
#     All six carried BlueStore from an old Ceph cluster: four raw, two as
#     LVM PVs of OSDs (VGs ceph-5b678724-..., ceph-20c92526-...). Rook will
#     not take a disk with a filesystem or PV on it, so all six were wiped on
#     2026-12-02 and are blank: the VGs removed, then for each disk (picked
#     by HGST WWN, /dev/disk/by-id/scsi-35000cca*, never by sdX letter, since
#     the NanoKVM's virtual USB disk moves the letters around) `wipefs -a`
#     and zeros over the first and last 100 MiB. sgdisk is not installed and
#     was not needed: none had a partition table.
#   - A GeForce GT 1030 (display only).
#
# Firmware (BIOS FFf), as found and as set on 2026-12-02: SVM was disabled
# and CSM enabled; both were changed (SVM on, CSM off). Secure Boot was off
# and in setup mode, which lanzaboote's key enrolment on the second boot
# needs (./secure-boot.nix); after it, `bootctl` reports "enabled (user)"
# (2026-12-02). AMD fTPM is on.
#
# Installed with nixos-anywhere on 2026-12-02 (see docs/estate/hellebore.md for the steps).
# Joins the hellebore Kubernetes cluster (./kubernetes,
# ipam.kubernetes.clusters.hellebore) the same way hellebore1 did: an etcd
# member add on a running member first, then `initialClusterState =
# "existing"` here.
{ den, ... }:
{
  den.aspects.hellebore2 = {
    includes = [
      den.aspects.bare-metal
      den.aspects.secure-boot
      den.aspects.agent-ro
      den.aspects.kubernetes
      den.aspects.hellebore-node
    ];

    # Joins an existing etcd cluster rather than bootstrapping from empty.
    nixos.services.etcd.initialClusterState = "existing";
  };
}
