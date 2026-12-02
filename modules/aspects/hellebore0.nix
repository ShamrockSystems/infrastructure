# hellebore0 -- rack compute node 0 (U15-U17), the first of three planned
# hellebore nodes and the first member of the hellebore Kubernetes cluster
# (./kubernetes, ipam.kubernetes.clusters.hellebore). Replaced an old Talos
# v1.10.1 install with plain NixOS.
#
# The X540's two 10G ports carry all three server VLANs; the 1G onboard is a
# spare. Addressed .20 (and ::20) from IPAM on every network, so the node
# keeps the same last octet everywhere:
#
#   trunk0     X540-AT2 port 1   1a:4b:24:aa:f6:ae  Et17  VLANs 30 + 40, both tagged
#     internet30                                          VLAN 30  shamrock-internet  MTU 1500
#     cluster40                                           VLAN 40  shamrock-cluster   MTU 9000
#   storage50  X540-AT2 port 0   1a:4b:24:aa:f6:ad  Et20  VLAN 50  shamrock-storage   MTU 9000
#   enp6s0     r8169 onboard 1G  10:ff:e0:c3:a3:a4  Et1   spare, unconfigured (Et1 stays in VLAN 30)
#              (enp5s0 while the HBA was out: the riser shifts its bus)
#
# Internet used to be on the 1G NIC; it moved onto the X540 trunk. The
# shared config (disk, networking, the reasons for both) is in
# ./hellebore-node.nix; the MACs and NVMe id it uses are in ../hosts.nix.
#
# The X540 ports cross over: port 1 goes to cluster and port 0 to storage, the
# reverse of port order. Observed from the live ISO on 2026-11-21 by putting
# each address on each port in turn: only this pairing got ARP replies from
# the Arista's VLAN 40 and 50 gateways (both 28:99:3a:7f:8d:6b).
# Physically, with the node racked, port 1 is the TOP port and port 0 the
# BOTTOM one: recabled top -> Et17, bottom -> Et20 on 2026-12-01, and after
# boot all three gateways answered on the expected interfaces, jumbo pings
# (8972 bytes, DF) included. The other hellebores share this hardware, so
# top = trunk should hold for them too, but check each card's MACs.
#
# Also seen at install, deliberately not configured:
#   - enp2s0f0u7 (48:da:35:6d:f7:4f, rndis_host): the NanoKVM PCIe's USB
#     gadget NIC. Left unmanaged, as on dandelion0 -- the KVM runs its own
#     DHCP there, and a second default route through it is not wanted.
#   - A GeForce GT 1030 (GP108). Display only; no driver is loaded for it.
#     Its option ROM is why Microsoft's keys are enrolled with ours.
#
# Secure Boot (./secure-boot.nix): TPM 2.0 is the AMD fTPM, and the firmware
# was in setup mode (no PK) at install, so lanzaboote enrolls its own keys on
# the reboot after first boot. CSM is disabled so the Secure Boot menu shows.
#
# Virtualisation: SVM was off in the BIOS from the Talos days ("SVM disabled
# (by BIOS) in MSR_VM_CR"); it is turned on, and kvm-amd loads, for KubeVirt
# or incus later.
{ den, ... }:
{
  den.aspects.hellebore0 = {
    includes = [
      den.aspects.bare-metal
      den.aspects.secure-boot
      den.aspects.agent-ro
      den.aspects.kubernetes
      den.aspects.hellebore-node
    ];
  };
}
