# Small hosts

## NUT nodes: Raspberry Pi Zero 2 W ×3

Each Pi reads one UPS over USB and serves it with NUT on `shamrock-power`.
They have 512 MB of RAM, so **nothing is ever built on them**: builds happen
on `helianthus-oci-a1flex4-24-000`.

| Host | UPS | Attachment |
|---|---|---|
| `nut-office` | CyberPower SL750U, office network shelf | WireGuard overlay over a home lease |
| `nut-rack-2200` | Tripp Lite SMART2200RM2U, rack | VLAN 62, TL-SG1024DE port 3 |
| `nut-rack-1500` | Tripp Lite SMART1500RM2U, rack | VLAN 62, TL-SG1024DE port 2 |

## Home network devices

Smart-home devices, cameras (ESP32-S3-CAM), printers, the SLZB-MR3U Zigbee and
Thread coordinator (custom ESPHome firmware, `reference/slzb-mr3u.yaml`) and
others. The list lives in `ipam.networks.home.dhcp.reservations`, along with
the address bands and how each MAC was identified.

## Not recorded in the repo yet

TODO(operator): rack power distribution (which hosts/switches plug into the
1500VA vs 2200VA UPS), greennet's chassis and board model, the PoE switch on
`br-home`, and any remaining BMCs/PDUs on `shamrock-mgmt` (the NanoKVMs are
recorded: `nanokvm-dandelion0` at `10.60.0.20`, `nanokvm-hellebore0` at
`10.60.0.21`, `nanokvm-hellebore1` at `10.60.0.22`, `nanokvm-hellebore2` at
`10.60.0.23`).

## Cloud VMs (`cloud-vm` platform: qemu guest, GRUB, swapfile, disko LVM)

| Host | Where | Notes |
|---|---|---|
| `helianthus-gcp-e2micro-000` | GCP e2-micro, x86_64 | 1 GB |
| `helianthus-oci-e2-1micro-000` | OCI E2.1.Micro, x86_64 | 1 GB; the dead-man's switch for cluster alerting (`services/heartbeat/`, off until its secrets exist) |
| `helianthus-oci-e2-1micro-001` | OCI E2.1.Micro, x86_64 | 1 GB |
| `helianthus-oci-a1flex4-24-000` | OCI A1.Flex, 2 OCPU / 12 GB as of 2026-12 (the name is an older shape), aarch64 | The fleet's aarch64 builder (by hand: `just pi-switch`; CI emulates aarch64 on the hellebores) |
