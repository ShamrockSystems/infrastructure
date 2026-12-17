# Networks

## Networks (from `ipam/default.nix`)

| VLAN | Name | IPv4 | Gateway on | Internet |
|---|---|---|---|---|
| 10 | home | 10.10.0.0/16 | greennet (`br-home`) | yes |
| 20 | transit | 10.20.0.0/31 | p2p greennet ↔ arista | n/a |
| 30 | shamrock-internet | 10.30.0.0/24 | arista | yes |
| 40 | shamrock-cluster | 10.40.0.0/24 | arista | no |
| 50 | shamrock-storage | 10.50.0.0/24 | arista | no |
| 60 | shamrock-mgmt | 10.60.0.0/24 | greennet | no |
| 61 | shamrock-oob | 10.61.0.0/29 | greennet | no |
| 62 | shamrock-power | 10.62.0.0/24 | greennet (VLAN + `wg-power`) | no |
| 63 | shamrock-swmgmt | 10.63.0.0/29 | greennet | no |

Internal zones served by bind on greennet: `lan.greencappuccino.net` and
`lan.shamrock.systems`. Public zones are in `modules/tofu/cloudflare/_zones.nix`.

VLANs 40 and 50 are MTU 9000 (their SVIs too) and send no IPv6 router
advertisements; hosts on the Arista's networks are addressed statically
(IPv4 and ULA `::<last octet>`). VLAN 30 has no GUA: its IPv6 egress is
NAT66'd on greennet.
