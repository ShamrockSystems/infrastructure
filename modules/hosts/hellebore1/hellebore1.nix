# hellebore1 -- rack compute node 1 (U12-U14), the second hellebore node.
# Same hardware as hellebore0 apart from the GPU SKU; the shared disk and
# network config is ./hellebore-node.nix, and the MACs and NVMe id it uses
# are in ../hosts.nix. Addressed .21 (and ::21) on every network from IPAM.
#
#   trunk0     X540-AT2 port 1   1a:4b:24:aa:a8:a7  Et18  VLANs 30 + 40, both tagged
#     internet30                                          VLAN 30  shamrock-internet  MTU 1500
#     cluster40                                           VLAN 40  shamrock-cluster   MTU 9000
#   storage50  X540-AT2 port 0   1a:4b:24:aa:a8:a6  Et21  VLAN 50  shamrock-storage   MTU 9000
#   enp6s0     r8169 onboard 1G  10:ff:e0:c3:a2:df  Et2   spare, unconfigured (Et2 in VLAN 30)
#
# Port pairing confirmed from the live ISO on 2026-12-01 by LLDP (tcpdump on
# each port, before the Arista had any config for them): port 1 hears
# Ethernet18, port 0 Ethernet21, the 1G Ethernet2 -- the same crossover as
# hellebore0.
#
# Also seen from the live ISO, deliberately not configured:
#   - enp2s0f0u7 (48:da:35:6d:06:e5, rndis_host): the NanoKVM PCIe's USB
#     gadget NIC (its Ethernet side is nanokvm-hellebore1 on shamrock-mgmt).
#     Left unmanaged, as on hellebore0.
#   - The SAS3008 HBA and its six HGST 2 TB SAS disks, for Rook/Ceph later.
#     All six carried BlueStore from an old Ceph cluster: four as LVM PVs of
#     OSDs (VGs ceph-cf369279-..., ceph-d274efc9-..., ceph-a2260060-...,
#     ceph-62359e84-...; only the first two were visible from the ISO), two
#     raw. Rook will not take a disk with a filesystem or PV on it, so they
#     were wiped blank on 2026-12-02, the same way as hellebore2's
#     (./hellebore2.nix).
#
# Firmware, as found and as set on 2026-12-01: SVM was disabled and CSM
# enabled; the operator turned SVM on and CSM off. Secure Boot was in setup
# mode, which is what lanzaboote's key enrolment on the second boot needs
# (./secure-boot.nix); after it, `bootctl` reports "enabled (user)"
# (2026-12-01). TPM 2.0 is present.
#
# Joined the hellebore Kubernetes cluster (./kubernetes,
# ipam.kubernetes.clusters.hellebore) after initial install via an etcd member
# add on hellebore0 and `initialClusterState = "existing"`.
{ den, ... }:
{
  den.aspects.hellebore1 = {
    includes = [
      den.aspects.bare-metal
      den.aspects.secure-boot
      den.aspects.agent-ro
      den.aspects.kubernetes
      den.aspects.hellebore-node
    ];

    # Joined an existing etcd cluster rather than bootstrapping from empty.
    nixos.services.etcd.initialClusterState = "existing";
  };
}
