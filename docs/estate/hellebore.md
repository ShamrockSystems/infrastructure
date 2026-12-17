# hellebore0, hellebore1, hellebore2: rack compute nodes

3U rack nodes (`hellebore0`–`hellebore2`), allocated `.20`–`.22` across
`shamrock-internet` (VLAN 30), `shamrock-cluster` (VLAN 40), and
`shamrock-storage` (VLAN 50) so each node shares the same last octet across
all three networks. The hardware is the same apart from the GPU SKU, so
`modules/aspects/hellebore-node.nix` holds the shared disk and network config
and each node's MACs and NVMe id are attrs in `modules/hosts.nix`.

`hellebore1` (Et18 trunk from X540 port 1 `1a:4b:24:aa:a8:a7`, Et21 storage
from port 0 `1a:4b:24:aa:a8:a6`, spare 1G `10:ff:e0:c3:a2:df` on Et2; pairing
confirmed by LLDP from the live ISO 2026-12-01) was installed with
nixos-anywhere on 2026-12-01. SVM was
turned on and CSM off in its BIOS; Secure Boot is on with lanzaboote's own
keys enrolled (`bootctl`: "enabled (user)", 2026-12-01).
nixos-anywhere notes from that install: with the kexec phase skipped it logs
in as root, so the key must be in the ISO's /root/.ssh too; `--build-on
remote` fails (the ISO rejects unsigned inputs from herdr), so build locally,
seeding the store from a sibling (`nix copy --no-check-sigs --from
ssh://hellebore0 <its system>`); and disko gives the ESP a new PARTUUID, so
add a firmware entry (`efibootmgr --create ... \EFI\systemd\systemd-bootx64.efi`)
before rebooting, or the board falls back to the ISO.

`hellebore2` (Et19 trunk from X540 port 1 `1a:4b:24:aa:f6:bc`, Et22 storage
from port 0 `1a:4b:24:aa:f6:bb`, spare 1G `10:ff:e0:c3:a3:76` on Et3; pairing
confirmed by LLDP from the live ISO 2026-12-02) was installed with
nixos-anywhere on 2026-12-02, the same way as hellebore1, and joined to the
cluster like hellebore1. Its sshd host keys were generated into the target before the
first boot (`ssh-keygen -A -f /mnt`), so the `.sops.yaml` entry could be
added before the host ever booted. SVM was turned on and CSM off in its
BIOS; Secure Boot is on with lanzaboote's own keys enrolled (`bootctl`:
"enabled (user)", 2026-12-02).

All 18 hellebore SAS disks held BlueStore from an old Ceph cluster (some
under LVM) and were wiped blank for Rook on 2026-12-02; the method, which
picks disks by WWN rather than `sdX` letter, is in `hellebore2.nix`.

`hellebore0` hardware (verified from BIOS and the NixOS live ISO):

- **Board:** Gigabyte B550 GAMING X V2 (BIOS `FFf`, 2025-03-11)
- **CPU:** AMD Ryzen 9 5900XT (16-core / 32-thread). SVM is enabled in the
  BIOS and `kvm-amd` loads (`/dev/kvm` present, checked 2026-11-24).
- **RAM:** 64 GB DDR4-3200 (2×32 GB in `DDR4_A2`, `DDR4_B2`)
- **Boot NVMe:** Crucial P310 500 GB (`nvme-CT500P310SSD8_25184FE99A10`)
- **NICs:** dual-port Intel X540-AT2 10G, crossed relative to port order and
  renamed by MAC: port 1 `1a:4b:24:aa:f6:ae` is `trunk0` on Arista Et17,
  carrying `internet30` (VLAN 30, `10.30.0.20`, MTU 1500, the default route)
  and `cluster40` (VLAN 40, `10.40.0.20`, MTU 9000); port 0
  `1a:4b:24:aa:f6:ad` is `storage50` on Et20 (VLAN 50, `10.50.0.20`, MTU
  9000). IPv6 is static ULA `::20` on each. Physically, with the node
  racked, the **top** X540 port is port 1 (trunk, Et17) and the **bottom**
  is port 0 (storage, Et20); verified live 2026-12-01. The other hellebores
  have the same hardware, so expect the same, but check their MACs. The
  onboard 1G r8169 (`enp6s0` with the HBA in, `enp5s0` without it,
  `10:ff:e0:c3:a3:a4`, Et1) is a spare. The X540 MACs are locally
  administered but permanent. The renames matter: the HBA's riser is on the
  chipset, and reinserting it renumbers the PCI buses behind the X540.
- **HBA:** LSI SAS3008 (`mpt3sas`, `04:00.0`) with 6× 2 TB HGST
  HUS72302CLAR2000 SAS HDDs, on a riser (for Rook/Ceph). Plugged back in
  2026-12-01. The board's chipset slots are PCIe 3.0 x2 (PCIEX2) or x1:
  it links at 8 GT/s x2 (of x8), about 2 GB/s, roughly what the six disks
  can stream.
- **GPU:** GeForce GT 1030 (display only)
- **TPM / Secure Boot:** AMD fTPM 2.0 enabled; Secure Boot on with
  lanzaboote's own keys enrolled (`bootctl`: "enabled (user)", 2026-11-24).
  CSM is disabled, which is what shows the Secure Boot menu.
- **OOB KVM:** NanoKVM PCIe (`nanokvm-hellebore0`, `10.60.0.21` on
  `shamrock-mgmt`); its USB gadget NIC appears on the host as `enp2s0f0u7`
  and is left unmanaged. Agent keyboard input through its MCP is delivered
  but screenshots trail by one frame: take two.

## Hazards

- **hellebore0's network change needs the Arista first.** Its internet and
  cluster VLANs moved onto the X540 trunk (Et17). Apply the Arista config
  (Et17 becomes a trunk) before `just test hellebore0`; until then the host
  keeps its old 1G path. The X540 interface renames only take effect at
  boot, so finish with `just switch` and a reboot.
