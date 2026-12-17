# Rack layout and patch panel

## Rack layout (20U)

Ordered top to bottom (U20 down to U1):

| Rack Units | Height | Equipment | Notes |
|---|---|---|---|
| U20 | 1U | Arista DCS-7050TX-64-R | Core L3 switch (`arista-7050tx`) |
| U19 | 1U | 24-port patch panel (front) + TP-Link TL-SG1024DE (rear) | Front/rear shared 1U; Easy Smart edge switch (`tl-sg1024de`) mounted at rear |
| U18 | 1U | Blank plate | Airflow / spacing |
| U15–U17 | 3U | `hellebore0` | Compute node 0 (NanoKVM PCIe at `10.60.0.21`) |
| U12–U14 | 3U | `hellebore1` | Compute node 1 (NanoKVM PCIe at `10.60.0.22`) |
| U9–U11 | 3U | `hellebore2` | Compute node 2 (NanoKVM PCIe at `10.60.0.23`) |
| U5–U8 | 4U | `dandelion0` | GPU node (NanoKVM Full at `10.60.0.20`) |
| U3–U4 | 2U | Tripp Lite SMART1500RM2U | 1500VA UPS (`nut-rack-1500`, `10.62.0.12`) |
| U1–U2 | 2U | Tripp Lite SMART2200RM2U | 2200VA UPS (`nut-rack-2200`, `10.62.0.11`) |

## Rack patch panel (24-port, U19 front)

All 24 patch panel ports map front-of-rack drops into the Arista DCS-7050TX-64-R
at U20. On the Arista's right-side 2×2 QSFP+ grid, ports follow the same
odd-top / even-bottom numbering as the 10GBASE-T ports: `49`/`51` top,
`50`/`52` bottom (`Ethernet52/1` is bottom-right).

| Panel # | Label | Device Connection | Arista Port | VLAN / Network | Purpose & Notes |
|---|---|---|---|---|---|
| 1 | `Wa-hel0` | `hellebore0` 1G NIC (`enp6s0`, `10:ff:e0:c3:a3:a4`) | `Ethernet1` | VLAN 30 `shamrock-internet` | Spare (unconfigured on the host) |
| 2 | `Wa-hel1` | `hellebore1` 1G NIC (`enp6s0`, `10:ff:e0:c3:a2:df`) | `Ethernet2` | VLAN 30 `shamrock-internet` | Spare (unconfigured on the host) |
| 3 | `Wa-hel2` | `hellebore2` 1G NIC (`enp6s0`, `10:ff:e0:c3:a3:76`) | `Ethernet3` | VLAN 30 `shamrock-internet` | Spare (unconfigured on the host) |
| 4 | *(spare)* | — | `Ethernet4` | — | Unassigned |
| 5 | *(spare)* | — | `Ethernet5` | — | Unassigned |
| 6 | *(spare)* | — | `Ethernet6` | — | Unassigned |
| 7 | `Cl-hel0` | `hellebore0` 10G NIC (`trunk0`) | `Ethernet17` | Trunk: tagged 30 `shamrock-internet` (`10.30.0.20`) + 40 `shamrock-cluster` (`10.40.0.20`) | Internet, BGP and LB ingress + cluster LAN |
| 8 | `Cl-hel1` | `hellebore1` 10G NIC (`trunk0`) | `Ethernet18` | Trunk: tagged 30 `shamrock-internet` (`10.30.0.21`) + 40 `shamrock-cluster` (`10.40.0.21`) | Internet, BGP and LB ingress + cluster LAN |
| 9 | `Cl-hel2` | `hellebore2` 10G NIC (`trunk0`) | `Ethernet19` | Trunk: tagged 30 `shamrock-internet` (`10.30.0.22`) + 40 `shamrock-cluster` (`10.40.0.22`) | Internet, BGP and LB ingress + cluster LAN |
| 10 | `St-hel0` | `hellebore0` 10G NIC (`storage50`) | `Ethernet20` | VLAN 50 `shamrock-storage` (`10.50.0.20`) | Storage / Ceph (no internet), MTU 9000 |
| 11 | `St-hel1` | `hellebore1` 10G NIC (`storage50`) | `Ethernet21` | VLAN 50 `shamrock-storage` (`10.50.0.21`) | Storage / Ceph (no internet), MTU 9000 |
| 12 | `St-hel2` | `hellebore2` 10G NIC (`storage50`) | `Ethernet22` | VLAN 50 `shamrock-storage` (`10.50.0.22`) | Storage / Ceph (no internet), MTU 9000 |
| 13 | `Co-dan0` | `dandelion0` 1G NIC (`enp8s0`, `30:9c:23:64:e9:83`) | `Ethernet33` | VLAN 30 `shamrock-internet` (`10.30.0.10`) | Internet + planned Cluster LAN (currently access VLAN 30 in EOS) |
| 14 | *(spare)* | — | `Ethernet34` | — | Unassigned |
| 15 | *(spare)* | — | `Ethernet35` | — | Unassigned |
| 16 | *(spare)* | — | `Ethernet36` | — | Unassigned |
| 17 | *(spare)* | — | `Ethernet43` | — | Unassigned |
| 18 | *(spare)* | — | `Ethernet44` | — | Unassigned |
| 19 | *(spare)* | — | `Ethernet45` | — | Unassigned |
| 20 | *(spare)* | — | `Ethernet46` | — | Unassigned |
| 21 | `St-dan0` | `dandelion0` 5GbE USB NIC (`enp3s0u1c2`, `f4:4d:ad:07:98:6b`) | `Ethernet52/1` *(QSFP+ #52, bottom-right, via QSA to 10G SFP+)* | VLAN 50 `shamrock-storage` (`10.50.0.10`) | CephFS `dandelion` mount at `/ceph`. RTL8157 on `cdc_ncm`, so MTU 1500 on a 9000 network (fine for Ceph's TCP) |
| 22 | `10/100` | TP-Link `TL-SG1024DE` port 1 (U19 rear) | `Ethernet47` | Trunk: native 63 (`shamrock-swmgmt`), tagged 60 (`shamrock-mgmt`), 62 (`shamrock-power`) | Edge switch uplink for 10/100 mgmt kit & NUT Pis |
| 23 | `WAN` | `greennet` 10G NIC (`enp1s0f0`) | `Ethernet48` | Trunk: native 20 (`transit`, `10.20.0.0/31`), tagged 60, 62, 63 | Upstream eBGP transit & mgmt trunk to border router |
| 24 | `Arista` | `greennet` 1G NIC (`enp4s0f0`) | `Management1` | `shamrock-oob` (`10.61.0.0/29`, switch at `10.61.0.2`) | Dedicated out-of-band link (CPU-attached, ZTP & `arista-deploy`) |
