# greennet: home router and hypervisor

Bare-metal Intel machine. It is in a different room from the rack, with two
cables between them.

| Interface | Role |
|---|---|
| `enp1s0f1` | 10G (ixgbe), primary WAN to the Fios ONT (links at 1G) |
| `enp4s0f1` | 1G (igb), backup WAN to Andrena via UniFi AP PoE injector (IPv4-only, `wan-failover`) |
| `enp1s0f0` | 10G (ixgbe), trunk to Arista Et48: transit (native VLAN 20), plus tagged 60 `mgmt60`, 62 `power62`, 63 `swmgmt63` |
| `enp6s0` | 1G, the only port of `br-home` (home network, untagged) |
| `enp4s0f0` | 1G, dedicated out-of-band link to the Arista's Management1 (`shamrock-oob`, ZTP) |

It runs incus with a single VM (Home Assistant OS) bridged onto `br-home`.

## Hazards

- **greennet changes can cut off your own access.** A bad networkd or firewall
  change drops the path you are deploying over. Prefer `just test greennet`,
  which a reboot reverts. The Arista apply has a 5-minute commit timer for
  the same reason.

- **Planned:** all access to the shamrock side (servers, mgmt, NUT) will move
  behind an ssh jump through greennet, and home → shamrock forwarding will be
  removed. Don't add new paths that depend on home devices reaching those
  networks directly.
