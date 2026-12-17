# Shamrock infrastructure

The whole Shamrock estate as one Nix flake: the NixOS hosts (a home router, a
GPU server, cloud VMs, Raspberry Pi UPS monitors), the configs of two switches,
the Cloudflare account (DNS, tunnels, Access, mTLS) through terranix/OpenTofu,
and the secrets they all need, sops-encrypted in git.

This file is a map. It says where each fact lives and doesn't copy it. Where
this file and the code disagree, the code wins, and this file should be
updated. Most files open with a long header comment explaining *why* they are
the way they are; read it before changing the file.

`CLAUDE.md` is a symlink to this file. Edit `AGENTS.md`.

---

## Layout

The root holds only the flake, the data every part of it derives from, and
`modules/`. Everything that *does* something lives under `modules/`, grouped by
what it acts on, with its helpers and its just recipes beside it.

| Path | What it holds |
|---|---|
| `flake.nix` | Inputs, and a bare `lib.evalModules` over `import-tree ./modules`. No flake-parts. |
| `ipam/default.nix` | **The address plan.** Networks, VLANs, leases, statics, switch port roles, ASNs. Plain Nix, no `lib`. |
| `keys/default.nix` | Public SSH keys shared by the hosts and the Arista. |
| `secrets/` + `.sops.yaml` | sops-encrypted YAML (`common.yaml`, `hosts/<host>.yaml`, `clusters/<cluster>.yaml` shared by a cluster's nodes, operator-only `cloudflare.yaml`, `easysmart.yaml`, `tofu.yaml`). `.sops.yaml` decides who can decrypt what. |
| `reference/` | Hand-loaded ESPHome configs and vendored firmware sources for devices this repo doesn't deploy. Reference only. |
| `justfile` | Host workflows (build, switch, secrets, Pis, HA, grants), and `mod` lines for the areas below that have their own recipes. `just` lists them all. |
| `modules/den.nix` | den entrypoint: imports den, sets up what every host gets, and passes every module `ipam`, `keys` and `secrets` (a path) as arguments. |
| `modules/hosts.nix` | **The fleet roster.** Every host, its system, `stateVersion`, and freeform attrs (`swapSizeGB`, `ups`, `hellebore`). |
| `modules/hosts/<name>/` | A host's own aspect (`<name>.nix`: platform, role, services) beside its `_hardware-configuration.nix` (`nixos-generate-config` output, trimmed, hardware only). |
| `modules/aspects/` | den aspects. `base`, `sops`, `dns` apply to every host; `cloud-vm`, `bare-metal`, `kubevirt-guest` are per-host platforms; `nut-node` is a role; `hellebore-node` is what every hellebore shares (disk, network), fed by per-host `hellebore` attrs in `hosts.nix`; `shamrock/` is the user and its nushell. |
| `modules/aspects/router/` | greennet's router: networkd, Kea DHCP, nftables firewall, FRR BGP, bind DNS, chrony NTP, Arista ZTP. |
| `modules/aspects/services/` | One file (or directory) per service, holding its NixOS config, DNS records and Cloudflare resources together. `home-assistant/` also holds the one-shot HAOS VM provisioner. |
| `modules/kubernetes/` | `node/`: Kubernetes nodes (containerd + nix-snapshotter, the node's PKI, etcd and the control plane as systemd units, the kubelet, the bootstrap applier, the source-build overlay, per-node facts). `clusters.nix`: clusters as den entities and their nixidy environments. `hellebore.nix`: the cluster's aspect (which apps). `apps/`: one aspect per app (RBAC, Cilium + BGP, CoreDNS, Istio ambient + Gateway API, Argo CD, cert-manager, metrics-server, VictoriaMetrics monitoring core, Rook/Ceph, the CSI snapshot controller, KubeVirt and CDI, OpenBao); an app that also needs host config (`rook-ceph-node`, `cert-manager-node`, `openbao-node`) or greennet DNS (`rook-ceph-dns`) carries those as extra aspects in the same file. `_pki-tool.nix`: the operator PKI tool. `k8s.just`. |
| `modules/network/` | Network gear that isn't NixOS. `arista/`: the 7050TX startup-config generator (from IPAM) and its diff/apply deploy tool. `easysmart/`: the TL-SG1024DE VLAN/PVID generator and its deploy tool (Node, over an ssh forward through greennet). Each has its `.just` module. |
| `modules/devshell.nix` | The operator toolchain: sops, age, ssh-to-age, just. |
| `modules/ci/` + `nixbot.toml` | What CI builds: the flake's `checks` (every host's system, the nixidy environments, the Arista config, the Cloudflare stack, nixfmt). nixbot (below) builds them on every PR and push to main. |
| `modules/tofu/` | OpenTofu stacks, one per account (`tofu.nix`: the stack option, class registration and wrapper; `tofu.just`). `cloudflare/`: the stack declaration, `_zones.nix`/`_account.nix`, and `_terranix/` (provider, IdPs, WAF, mTLS, and `records/` grouped by purpose). `cloudflare/mtls/`: the client-cert tool, `mtls.just`, and the committed CSRs under `csr/<zone>/`. Private keys never are. `openbao/`: the OpenBao stack (provider, auth methods). |
| `.tofu/<stack>/` | Gitignored OpenTofu workdir: provider cache, the symlinked config and backend, plaintext state backups taken after each apply. The state itself is in the cluster's object store (`s3://tofu-state/<stack>/`, encrypted by OpenTofu; `modules/tofu/tofu.nix`). Not a source of anything. |

Files and directories under `modules/` whose name starts with `_` are skipped
by import-tree: they are plain Nix (helpers, generators, hardware scans)
imported by the module beside them. Every flake package is defined in the
module next to the code it builds; there is no central outputs file.

---

## Architecture

### den aspects

Everything in `modules/` is a [den](https://github.com/denful/den) module,
loaded automatically by import-tree. If you add a file under `modules/`, it is
imported. You don't have to register it anywhere.

- A host is declared in `modules/hosts.nix` under `den.hosts.<system>.<name>`.
  den creates `den.aspects.<name>` for it, and the host's own aspect
  (`modules/hosts/<name>/<name>.nix`) adds its `includes`: its platform
  (`cloud-vm` or `bare-metal`), its role, and its services.
- Take the repo's data as module arguments (`{ ipam, keys, secrets, ... }:`,
  set in `den.nix`), never by `import ../../../ipam`.
- Fleet-wide config goes on `den.schema.host.includes` (see `base.nix`,
  `sops.nix`, `dns.nix`). Platform config is opt-in per host so that, for
  example, greennet never gets the cloud images' GRUB settings.
- Aspects that need host facts take `{ host, ... }:` and read freeform attrs
  such as `host.swapSizeGB` or `host.ups`.

### Custom classes: one aspect, several kinds of consequence

Den classes besides `nixos` let one service aspect carry everything it needs:

- **One class per OpenTofu stack** (`modules/tofu/tofu.nix`). Declaring
  `shamrock.tofu.stacks.<name>` registers `<name>` as a class and a
  flake-scope policy that collects it from the whole tree into one stack,
  `.#tofu-<name>`. Today there are two. **`cloudflare`**: an aspect included on
  any host writes `cloudflare.resource...` and its records land in the one
  account-wide config. **`openbao`** (`modules/tofu/openbao/`): the cluster's
  OpenBao, whose roles and policies sit beside what uses them
  (`openbao.resource.vault_...`, e.g. the backup job's in
  `apps/openbao.nix`), run with the operator's own `bao login` token. A stack per account keeps credentials, state and blast
  radius apart; adding OCI or GCP is one `stacks.<name>` declaration (provider,
  sops keys) and then `oci.resource...` on the aspects that need it. Aspects
  get zone and account ids from the `cloudflare` module argument.
- **`k8s-bootstrap`** and **`k8s`** (`modules/kubernetes/clusters.nix`):
  Kubernetes manifests as nixidy modules, collected at each cluster entity.
  See the Kubernetes section.
- **`dns`** (`modules/aspects/dns.nix`): internal DNS records. These are routed
  into `nixos` as `shamrock.dns` and rendered only on greennet
  (`router/dns.nix`). On any other host they do nothing.

The pattern is `modules/aspects/services/home-assistant/home-assistant.nix`: an
internal record, the Cloudflare tunnel, its ingress, and the public CNAME, all in one
aspect that greennet includes. `modules/tofu/cloudflare/cloudflare.nix` also
loads every file under its `_terranix/` (the `records/` there are for things
that don't belong to a service in this repo).

### IPAM is the source of truth

`ipam/default.nix` holds the address plan. greennet's networkd, Kea, nftables,
FRR prefix-lists, chrony and bind, the Arista startup-config, and the
TL-SG1024DE config are all generated from it, so the router and the switches
can't disagree.

- The VLAN id is the anchor: VLAN *N* is `10.N.0.0/16` (reserved whole) and
  `fd91:c924:a9ee:N::/64` (ULA). The GUA subnet id is also *N*, which works
  while VLAN ids stay ≤ 99.
- `gatewayOn` says which box routes a network: `greennet` (it gets an interface
  there) or `arista` (greennet learns it over BGP).
- Use the derived views and lookups: `localNetworks`, `routedNetworks`,
  `internetNetworks`, `isolatedNetworks`, `reservationByName`, `staticByName`,
  `nodeByName`, `ulaOf`. The lookups **throw** when a name is missing, so a
  typo fails evaluation instead of handing out a random MAC or address.
- It's importable from anywhere (`import ../../ipam`), and exported as
  `nix eval .#ipam`.

### Routing and policy

- **greennet** is the border router. It holds the WAN (Fios, DHCPv6-PD /56)
  and the gateways for `home`, `shamrock-mgmt`, `shamrock-oob`,
  `shamrock-power` and `shamrock-swmgmt`.
- The **Arista** is the L3 gateway for the shamrock server VLANs (30, 40, 50).
  It runs eBGP with greennet (AS 65001 to AS 65000) over a transit /31 on the
  trunk's native VLAN 20. Management networks are deliberately not routed by
  the switch, so they keep working when its routing is broken.
- **"No internet" is enforced by the firewall, not by routing.**
  `router/firewall.nix` (notnft DSL emitting nftables JSON, applied by the
  repo's own unit with a dry run first) decides what crosses greennet.
  `br-home` is unfilterable between home devices (`bridge-nf-call-iptables=0`).
  That's why sensitive devices on it (SLZB-MR3U, nut-office) are reached
  through WireGuard tunnels into greennet.

### Public access

Things reachable from outside go through **remotely configured Cloudflare
tunnels**: the ingress is declared in terranix, and the connector needs only a
token. Tunnel tokens are created out of band and pasted into sops. They are
never read back through the provider, because that would write a live
credential into OpenTofu state. The Kubernetes cluster has its own tunnel,
with connectors in the cluster, in front of its ingress Gateway (see the
Kubernetes section). Operator-only apps sit behind the
`cloudflare_zero_trust_access_policy.operator` Access policy
(`dandelion0.nix`), and the only Access identity provider is Keycloak at
`id.shamrock.systems`, in the cluster (Kubernetes section). From inside the
home network, bind's RPZ resolves public names such as
`ha.greencappuccino.net` straight to the internal address.

greennet runs its own tunnel connector (`services/greennet-tunnel.nix`). It
carries **WARP private-network routing** for `ipam.warp.targets`:
`shamrock-internet`, greennet itself at `10.20.0.0` (ssh and DNS), Home
Assistant's web UI, and each Kubernetes cluster's API ClusterIP and load
balancers. So every deploy recipe works from away without depending on
dandelion0: reach greennet as `10.20.0.0` (its `greennet.lan` name is the
home address, which is not routed). WARP resolves the `lan.*` zones through
greennet (local domain fallback). The connector runs on greennet itself, so
the forward chain never sees its traffic. Its reach, ports included, is
enforced by the `tunnel_out` output chain in `router/firewall.nix`, keyed on
the `cloudflared` user.

---

## Physical estate

### greennet: home router and hypervisor

Bare-metal Intel machine. It is in a different room from the rack, with two
cables between them.

| Interface | Role |
|---|---|
| `enp1s0f1` | 10G (ixgbe), WAN to the Fios ONT (links at 1G) |
| `enp1s0f0` | 10G (ixgbe), trunk to Arista Et48: transit (native VLAN 20), plus tagged 60 `mgmt60`, 62 `power62`, 63 `swmgmt63` |
| `enp6s0` | 1G, the only port of `br-home` (home network, untagged) |
| `enp4s0f0` | 1G, dedicated out-of-band link to the Arista's Management1 (`shamrock-oob`, ZTP) |

It runs incus with a single VM (Home Assistant OS) bridged onto `br-home`.

### Arista DCS-7050TX-64: rack core switch

48× 10GBASE-T (Et1–48) and 4× QSFP+ (Et49/1–Et52/1, arranged in a 2×2 grid:
49/51 top, 50/52 bottom). EOS 4.28.11M, an EOL image, kept offline on purpose.
Config is generated by `modules/network/arista/_startup-config.nix`, delivered
once by ZTP, and changed after that with `just arista diff` / `arista apply`,
or by CI's `deploy-arista` on a merge that changes it, once the operator
approves it in grants (the same tool, as EOS user `nixbot` through deploy-jump
on greennet). CI logs in with a 10-minute certificate from the deploy CA that
only that approval can get (principal `arista-approved`; the switch trusts the
CA from a file put in its `ssh-ca-key:` store by hand, `modules/ci/_deploy-ca.nix`).
The switch's SSH host key is pinned (`keys.hostKeys.arista`). Its SSH server
accepts connections only from greennet's out-of-band address (service ACLs
`MGMT-SSH`/`MGMT-SSH6`; every login, `just arista` and CI alike, arrives that
way), and eAPI is off.

- Et48: trunk to greennet. Et47: trunk to the TL-SG1024DE (native VLAN 63).
  Et17: `hellebore0` trunk (VLANs 30 + 40, both tagged). Et20: `hellebore0`
  storage (access VLAN 50). Et1: `hellebore0`'s spare 1G (access VLAN 30,
  unconfigured on the host). Et18 / Et21 / Et2: the same for `hellebore1`,
  and Et19 / Et22 / Et3 for `hellebore2`.
  Et33: `dandelion0` (access VLAN 30). Et52/1 (bottom-right QSFP+ via QSA to SFP+
  10GBASE-T): `dandelion0` 5GbE storage NIC (access VLAN 50, `flowcontrol
  receive on`: the SFP+ rate-adapts 10G down to 5G and needs the switch to
  honour its PAUSE frames).
  Management1: OOB cable to greennet. See the patch panel table below for the
  full 24-port map.
- **Fans:** the stock fans were replaced with lower-RPM ones that ignore PWM.
  The speed command is pinned to 38% (`ipam switches.arista.fanSpeedPercent`).
  Commanding more makes EOS mark the fans Failed and **shut the switch down**.
  Don't change it.

### TP-Link TL-SG1024DE: rack edge switch (Easy Smart)

This is for gear that can't link on the Arista's 10GBASE-T ports (10/100
management equipment, the NUT Pis). Port roles come from IPAM
`switches.easysmart` and `modules/network/easysmart/_config.nix`:

- port 1: uplink trunk to the Arista
- ports 2 and 3: NUT Pis (VLAN 62)
- port 24: recovery port (VLAN 63; plug in a laptop as 10.63.0.3/29)
- every other port: `shamrock-mgmt` (VLAN 60)

Its web UI and management live on the `shamrock-swmgmt` /29 and are reachable
only from greennet. `just easysmart apply` reaches it through an ssh forward;
CI's `deploy-easysmart` (on a merge that changes the generated config, after
the operator approves it in grants) through deploy-jump, whose line for that
effect's certificate forwards to the switch's :80 and nothing else
(`services/wg-deploy.nix`). Its password is `kv/switches/easysmart` in
OpenBao for CI (readable only with the token an approval mints) and
`secrets/easysmart.yaml` for the recipe.

### dandelion0: rack GPU node

Threadripper 2920X on an MSI X399 Gaming Pro Carbon AC, with 128 GB of DDR4.
GPUs: Quadro P4000 and 3× Tesla P40, all Pascal (the third P40 replaced a
Tesla P100 on 2026-11-30). The NVIDIA
driver is pinned to `legacy_580` and CUDA to 12.x, the last versions that
support Pascal. Root is an SSD. `/data` is a 2 TB SMR HDD (ST2000DM008) for
models that can be downloaded again; it isn't backed up. Its onboard NIC is on
`shamrock-internet` (10.30.0.10). A NanoKVM is attached by USB, and its gadget
NICs are deliberately left unmanaged.

Hardware facts that aren't obvious from the config:

- **Only 3 of 4 memory channels work.** The board was salvaged and the socket
  repaired; channel B is dead for good. Never suggest moving DIMMs into it.
  NUMA node 1 has more bandwidth, so pin bandwidth-heavy CPU work there.
- **P40 power brake:** the board asserts PCIe pin B30 (PWRBRK#), and all three
  P40s have Kapton tape over it. If P40 performance drops to about ¼, check
  `clocks_event_reasons` for 0x80 and check the tape. `nvidia-smi` clock
  readings hide this.
- **GPU P2P** works only between the P40s (all three pairs report OK), and
  only with `iommu=pt` (set in `dandelion0.nix`). Units opt in with `GGML_CUDA_P2P=1`. If `iommu=pt` is ever
  removed, P2P corrupts data or hangs.
- **The third P40 (CUDA2, `42:00.0`; `41:00.0` before the NVMe went in on
  2026-12-15) sits in an x8 slot** (6.7 GB/s measured, against 13.2 for the
  others) and shares a root port with CUDA3. The P4000 (`0a:00.0`) links at
  x8 too. CUDA0/CUDA1 hang off NUMA node 0, CUDA2/CUDA3 and the NVMe off node 1. Its ECC is
  off, like the others'; a P40 with ECC on shows 23040 MiB instead of 24576.
- llama.cpp on `/data` (SMR): use `-lzm off -lm none`.
- **`/nvme`** is a 1 TB NVMe (`41:00.0`, Gen3 x4, ~312K random reads/s) for
  models read at random and large files that were slow to load from the SMR
  HDD: the experts and Engram table of DeepSeek-V4.1 (`llama-dsv41`), the
  active Qwen3.8-Flash-Next quant and MTP head (moved 2026-12-16), Strata's
  pack and MTP state, and Qwen4-35B-A3B (UD-Q4_K_XL plus its 40.96 GB BF16
  engram table). The older copies on `/data` are kept until space is needed.
  Mounted by label `models-nvme`, not managed by disko.

### hellebore0, hellebore1, hellebore2: rack compute nodes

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

### Rack layout (20U)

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

### Rack patch panel (24-port, U19 front)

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

### NUT nodes: Raspberry Pi Zero 2 W ×3

Each Pi reads one UPS over USB and serves it with NUT on `shamrock-power`.
They have 512 MB of RAM, so **nothing is ever built on them**: builds happen
on `helianthus-oci-a1flex4-24-000`.

| Host | UPS | Attachment |
|---|---|---|
| `nut-office` | CyberPower SL750U, office network shelf | WireGuard overlay over a home lease |
| `nut-rack-2200` | Tripp Lite SMART2200RM2U, rack | VLAN 62, TL-SG1024DE port 3 |
| `nut-rack-1500` | Tripp Lite SMART1500RM2U, rack | VLAN 62, TL-SG1024DE port 2 |

### Home network devices

Smart-home devices, cameras (ESP32-S3-CAM), printers, the SLZB-MR3U Zigbee and
Thread coordinator (custom ESPHome firmware, `reference/slzb-mr3u.yaml`) and
others. The list lives in `ipam.networks.home.dhcp.reservations`, along with
the address bands and how each MAC was identified.

### Not recorded in the repo yet

TODO(operator): rack power distribution (which hosts/switches plug into the
1500VA vs 2200VA UPS), greennet's chassis and board model, the PoE switch on
`br-home`, and any remaining BMCs/PDUs on `shamrock-mgmt` (the NanoKVMs are
recorded: `nanokvm-dandelion0` at `10.60.0.20`, `nanokvm-hellebore0` at
`10.60.0.21`, `nanokvm-hellebore1` at `10.60.0.22`, `nanokvm-hellebore2` at
`10.60.0.23`).

---

## Virtual estate

### Cloud VMs (`cloud-vm` platform: qemu guest, GRUB, swapfile, disko LVM)

| Host | Where | Notes |
|---|---|---|
| `helianthus-gcp-e2micro-000` | GCP e2-micro, x86_64 | 1 GB |
| `helianthus-oci-e2-1micro-000` | OCI E2.1.Micro, x86_64 | 1 GB |
| `helianthus-oci-e2-1micro-001` | OCI E2.1.Micro, x86_64 | 1 GB |
| `helianthus-oci-a1flex4-24-000` | OCI A1.Flex, 2 OCPU / 12 GB as of 2026-12 (the name is an older shape), aarch64 | The fleet's aarch64 builder (by hand: `just pi-switch`; CI emulates aarch64 on the hellebores) |

### Networks (from `ipam/default.nix`)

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

### Kubernetes: the `hellebore` cluster

Declared in `ipam.kubernetes.clusters.hellebore`, built by
`modules/kubernetes/`. Every node runs etcd, the
control plane and workloads.

| What | IPv4 | IPv6 | Leaves the cluster? |
|---|---|---|---|
| Pods | `10.244.0.0/16` (/24 per node) | `fd91:c924:a9ee:244::/64` (Cilium pool `/96`, /112 per node) | No, masqueraded to the node |
| Services | `10.245.0.0/16` | `fd91:c924:a9ee:245::/108` | Only `10.245.0.1` (the API) |
| Load balancers | `10.246.0.0/24` | `fd91:c924:a9ee:246::/112` | Yes, /32 and /128 over BGP |

- **Kubernetes 1.36** built from source by Nix (`modules/kubernetes/node/_overlay.nix`),
  run as systemd units, not kubeadm static pods. kubeadm only issues
  certificates. No in-tree cloud code exists upstream any more.
- **containerd 2.x + nix-snapshotter**: Pods can use `nix:0/nix/store/...`
  images; CoreDNS runs from one. A nix-snapshotter fault stops all pulls.
- **Cilium 1.20**: the CNI only. Kube-proxy replacement, native routing on
  `cluster40`, dual-stack, BGP (AS 65010) from every node to the Arista over
  `internet30`, load-balancer addresses. Agents reach the API as
  `k8s-api.localhost` (an /etc/hosts entry on every node). Configured to sit
  under Istio ambient: `cni.exclusive=false`, `socketLB.hostNamespaceOnly`,
  iptables masquerade (ambient breaks under BPF masquerade), and no Cilium
  Envoy or L7 policy.
- **Istio 1.32 ambient** (`modules/kubernetes/apps/istio.nix`): the service
  mesh. istiod, istio-cni and ztunnel, rendered by `istioctl manifest
  generate` from an IstioOperator (no Helm). The istioctl pinned in
  `node/_overlay.nix` sets the version, both charts and images. Bootstrap,
  like Cilium, with the Gateway API CRDs (v1.6.1, experimental channel).
  A namespace joins with the label `istio.io/dataplane-mode=ambient`:
  argocd, cert-manager, canary, istio-ingress, cloudflared, cnpg-system and
  nix-cache have it. rook-ceph doesn't
  (host networking isn't captured). A namespace with NetworkPolicies must
  allow TCP 15008 (HBONE) in first, or meshed traffic is dropped (argocd's
  `allow-hbone`). Ingress is the Gateway API `Gateway`
  `istio-ingress/ingress` at `10.246.0.11` / `::11` (`ipam ...
  loadBalancers.addresses.ingress`), HTTP on :80; apps attach HTTPRoutes.
  Public names reach it through the cluster's own tunnel (`hellebore`), whose
  connectors are pods in the cluster (below). The
  `allow-ambient-hostprobes` CiliumClusterwideNetworkPolicy lets kubelet
  probes (SNATed from 169.254.7.127) through any future default-deny. Istio
  documents its dual-stack settings (set here) for sidecars only, so
  check IPv6 before relying on it in the mesh. Debug with `istioctl
  ztunnel-config workloads` (istioctl is on the nodes).
- **API off-cluster**: `api.hellebore.lan.shamrock.systems` → `10.245.0.1`,
  the `kubernetes` Service's ClusterIP, announced by Cilium. Presents a
  Let's Encrypt certificate (DNS-01, Cloudflare token in
  `secrets/clusters/hellebore.yaml`) for that name, the cluster CA's
  certificate otherwise. IPv4 only: the apiserver gives that Service one
  family.
- **Public ingress** (`modules/kubernetes/apps/cloudflared.nix`): the
  `hellebore` Cloudflare tunnel, one catch-all ingress rule to the Gateway's
  Service, connectors as a cloudflared Deployment (one per node, PDB, Nix
  image) in namespace `cloudflared`. Not greennet's connector: that one is
  the IdP and WARP path, kept apart from app traffic. Publishing an app is an
  HTTPRoute plus a proxied CNAME to the tunnel on an aspect greennet includes
  (`canary-public` in `canary.nix`), and an Access app if it is private.
  One label under the zone (`<app>.shamrock.systems`, what Universal SSL
  covers), never a wildcard. The token is `cloudflared/tunnel-token` in
  `secrets/clusters/hellebore.yaml`, enabled by
  `shamrock.kubernetes.cloudflared.tunnelToken`. Standing check:
  `https://canary.shamrock.systems`.
- **PostgreSQL** (`modules/kubernetes/apps/cnpg.nix`): the CloudNativePG
  operator (chart 0.29.2, operator 1.30.2) in `cnpg-system`, two replicas.
  A database is a CNPG `Cluster` in its app's namespace, on `ceph-block`;
  its app reads the `<cluster>-app` Secret. The admission webhooks fail
  closed, so with no operator running, no Cluster can be changed.
- **Nix binary cache** (`modules/kubernetes/apps/nix-cache.nix`): attic in
  namespace `nix-cache`, so nodes can start day-2 Nix images (bootstrap
  images are in the node closure; day-2 ones are not). Metadata in a CNPG
  Cluster `attic-db` (3 instances), NAR chunks in the RGW bucket
  `nix-cache`; `atticd` (monolithic: migrations, GC) plus `atticd-api` ×2
  behind the LoadBalancer `http://10.246.0.12/hellebore` (`ipam ...
  addresses.cache`), which nodes substitute from once
  `shamrock.kubernetes.nixCache.substitute` is on (public key in
  `keys/default.nix`), as do KubeVirt VMs with `network.nixCache` (herdr,
  nixbot; pull only). `just k8s render` pushes the rendered environment
  before committing it, with a one-hour token minted in the atticd pod,
  straight to the load balancer (from home, WARP or herdr); `just k8s
  cache-push` does only the push. nixbot holds the one standing push token
  (this cache only); agents never get one, since whatever is in the cache
  is signed by the key every node trusts. An L4 AuthorizationPolicy lets only atticd, the
  instances and the CNPG operator reach the database. No time-based
  retention.
- **Identity: Keycloak** (`modules/kubernetes/apps/keycloak.nix`), which replaced
  Pocket ID on greennet as `id.shamrock.systems` (realm `shamrock`). The
  official keycloak-operator runs it (2 instances, CNPG `keycloak-db`), and
  edp-keycloak-operator configures it from CRs: the Access client, the
  `kubernetes` IdP and one `federated-jwt` client per workload
  (`shamrock.keycloak.workloads.<client>`; how a pod uses it:
  `apps/_workload-identity.nix`, check: canary's `workload-identity-probe`).
  People log in with passkeys (no SMTP: an admin issues a temporary password,
  the user registers a passkey, the admin deletes the password). Only the
  realm and `/resources` are public; the admin console is
  `kubectl -n keycloak port-forward svc/keycloak-service 8080`, then
  http://localhost:8080/admin. Its sync waves depend on Argo health checks
  for the official operator's kinds (`argocd.nix`). Secrets: sops
  `keycloak/*` behind `shamrock.kubernetes.keycloak.secrets`. Being the only
  Access IdP, a cluster outage stops new Access sessions (operator's call,
  2026-12-03). Pocket ID, the IdP before it, ran on greennet until
  2026-12-03.
- **PKI**: cluster CAs in `secrets/clusters/hellebore.yaml` (`pki/`), created
  once with `just k8s pki-init`. Each node issues its own leaves
  (`kubernetes-pki.service`) and renews them daily within 30 days of expiry.
- **Admin access** is RBAC, never `system:masters`: group
  `shamrock:cluster-admins` (people, `just k8s kubeconfig <name>`) and
  `shamrock:agents-admin` (herdr, for a while: `just k8s agent-grant`, a
  client certificate of 30 minutes by default, kept as break-glass). The
  usual way herdr gets admin is a grant the operator approves at
  `grants.shamrock.systems` (`herdr-grant k8s`, below): a token of the
  ServiceAccount `grants/agents-admin`, bound to cluster-admin, minted by
  OpenBao for 10 minutes to 12 hours. herdr's standing
  kubeconfig (`shamrock:agents`, `just k8s agent-kubeconfig`) only reads,
  no Secrets, exec or VM console, since 2026-12-16: with cluster-admin it
  could reach everything OpenBao protects (`modules/kubernetes/apps/rbac.nix`).
  A new CRD group is unreadable to it until listed there. On a node,
  `sudo kubectl` uses kubeadm's admin.conf.
- **Manifests** are den aspects rendered by nixidy
  (`modules/kubernetes/clusters.nix`). Each cluster is a den `cluster`
  entity; its aspect (`modules/kubernetes/hellebore.nix`) includes app
  aspects (`modules/kubernetes/apps/`) whose `k8s-bootstrap` or `k8s` key is
  a nixidy module (typed resources, Helm releases from pinned charts, or
  `yamls` for CRD kinds nixidy has no types for). `k8s-bootstrap` (RBAC,
  Cilium, CoreDNS, Gateway API CRDs, Istio, Cilium BGP, Argo CD) renders to `.#nixidyEnvs.x86_64-linux.<cluster>-bootstrap`
  and is applied by every node's `kubernetes-bootstrap.service` in
  `bootstrapWave` order. `k8s` (day-2) renders to
  `.#nixidyEnvs.x86_64-linux.<cluster>`; on every push to main, nixbot's
  `k8s-render-<cluster>` effect (`modules/ci/effects.nix`) pushes its images
  to attic and commits it to the orphan `manifests` branch (`<cluster>/`) as
  `shamrock-ci[bot]`, and Argo CD syncs it from there, within a second of the
  push (the webhook below). `just k8s render` does
  the same by hand (CI down, or `--dry-run`).
  An app aspect must be included by the cluster aspect, not a host: a class
  key lands in the scope that includes it.
- **Argo CD** (`modules/kubernetes/apps/argocd.nix`) is itself bootstrap,
  so it never depends on itself to exist. Its root Application (`apps`)
  syncs `<cluster>/apps/` on the `manifests` branch, where nixidy writes one
  Application per `k8s` app, all auto-synced with prune and self-heal. It
  never manages the bootstrap set. The repository is private: Argo reads it
  with a deploy key from `secrets/clusters/<cluster>.yaml`
  (`argocd/repo-key`), enabled by `shamrock.kubernetes.argocd.repoKey`
  (steps in `modules/kubernetes/node/bootstrap.nix`). No SSO, and the UI and API
  are not published: the admin path is a port-forward, and since the server runs
  with `server.insecure` (the webhook's TLS ends at the Gateway) it is
  `kubectl -n argocd port-forward svc/argocd-server 8080:80` and http. The one
  public path is the GitHub webhook: `argocd.shamrock.systems/api/webhook`, on
  the `hellebore` tunnel behind Access with a bypass policy for that path (the
  `argocd-public` shape is nixbot's), and the HTTPRoute in the app routes
  **only** that path, which is what keeps `argocd-server` (open in-cluster: dex
  off) off the internet. Argo checks every delivery's `X-Hub-Signature-256`
  against `webhook.github.secret`, from sops `argocd/webhook-secret` merged into
  `argocd-secret` by the bootstrap unit, off until
  `shamrock.kubernetes.argocd.webhookSecret` is on.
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
  `kubectl -n rook-ceph exec deploy/rook-ceph-tools -- ceph -s`.
- **Secrets and identity: OpenBao** (`modules/kubernetes/apps/openbao.nix`,
  design in its header), at `https://bao.lan.shamrock.systems` (LB `10.246.0.14`,
  internal only), 3 servers (Raft on `ceph-block`, one per node), Let's Encrypt
  TLS. Shamir 5 shares, threshold 2: one sealed to each hellebore's TPM
  (`systemd-creds`, PCR 7 only), whose `openbao-unseal.service` submits it to
  every sealed server, so any two nodes unseal it by themselves; the
  operator holds the other two (password vault, YubiKey). People log in
  with Keycloak (`bao login -method=oidc`); there is no standing root token.
  The ceremony (`just bao init|rekey|unseal|root|bootstrap`) runs on the
  operator's workstation only, never in herdr: agents never see a share or
  a root token. A node whose share stops decrypting (BIOS update, Secure
  Boot keys) needs a `just bao rekey`, then a bump of `unsealGeneration`.
  Auth methods, roles and policies are the `openbao` OpenTofu stack; pods
  log in with a projected token of audience `openbao` (`kubernetes` auth),
  nixbot effects with their ID tokens (`nixbot`), workloads with Keycloak
  tokens (`keycloak`). A CronJob saves a Raft snapshot daily into the RGW
  bucket `openbao-backup` (30 days); a snapshot opens only with the shares
  current when it was taken. The deploy SSH CA (`ssh-deploy`,
  `modules/ci/deploy-ca.nix`) signs CI's deploy effects 10-minute
  certificates, each valid only for its own host's `deploy` user (and
  `deploy-jump`), once `keys.deployCa` is set; break-glass is the
  operator's own `just switch`, which doesn't need OpenBao.
- **Virtual machines: KubeVirt v1.10 + CDI v1.67**
  (`modules/kubernetes/apps/kubevirt.nix`), day-2, each its upstream
  operator plus the KubeVirt/CDI object Argo keeps (both refuse to
  uninstall while VMs or DataVolumes exist). Pod network only, masquerade
  binding, dual-stack (the guest is `10.0.2.2` and `fd10:0:2::2`, NATed
  to its pod's addresses; NixOS guests set IPv6 statically, as
  virt-launcher sends no router advertisements) (no Multus, so no secondary or migration networks; migrations
  run pod to pod over `cluster40`). Disks on `ceph-block` (RBD Block RWX,
  live-migratable), persistent EFI/TPM state on `hellebore-fs`. Drains and
  KubeVirt upgrades live-migrate VMs (`evictionStrategy: LiveMigrate`: a VM
  that cannot migrate blocks the drain). Not in the ambient mesh. A VM
  gets Keycloak workload identity with `serviceAccountName` plus the label
  `shamrock.systems/keycloak-token: "true"` on its template and a
  `containerPath` volume for `/var/run/secrets/keycloak` shared over
  virtiofs (a MutatingAdmissionPolicy adds the token; root:107 in the
  guest; the file's header has the details). `virtctl` (1.10, a flake
  package: herdr and the devshell) reaches VMs through the API server:
  `virtctl -n <ns> port-forward --stdio=true vmi/<name> 22` as an ssh
  ProxyCommand; NixOS VMs are hosts in `hosts.nix` (`kubevirt-guest`,
  checklist below; first one `vm-canary`) (the `vmi/<name>.<ns>` form no longer parses). Raw block
  volumes need containerd's `device_ownership_from_security_context`
  (`node/containerd.nix`), which QEMU and CDI's importer (non-root) rely
  on.
- **Monitoring core** (`modules/kubernetes/apps/victoria-metrics.nix`):
  namespace `monitoring` (ambient mesh), two Argo apps:
  `victoria-metrics-operator` owns the namespace, the pinned VictoriaMetrics
  operator chart 0.69.0 / operator v0.76.0 (cert-manager webhook
  certificate, `VM_PROMETHEUSCONVERTERADDARGOCDIGNOREANNOTATIONS=true`,
  `VM_ENABLEDPROMETHEUSCONVERTEROWNERREFERENCES=true`, server-side apply)
  and the six prometheus-operator CRDs (`monitoring.coreos.com`, v0.96.0);
  `victoria-metrics` holds VMSingle (`vmsingle-hellebore`, 90d, 50Gi on
  `ceph-block`), VLSingle (`vlsingle-hellebore`, 30d, 50Gi, 45GB disk cap),
  VMAgent (`vmagent-hellebore`, StatefulSet, 10Gi persistent queue,
  `selectAllByDefault`, external label `cluster=hellebore`), VLAgent
  (`vlagent-hellebore`, DaemonSet from `spec.k8sCollector.enabled`, one pod
  per node tailing `/var/log/pods` into VLSingle at `/insert/native`; stream
  fields `kubernetes.pod_namespace`, `kubernetes.pod_name`,
  `kubernetes.container_name` and `kubernetes.pod_node_name`; queue and
  checkpoints on a `/var/lib/vlagent-data` hostPath with a 1 GiB cap; no
  namespace filtered and no Kubernetes Events, which has no VLAgent
  collector), the pinned
  kube-state-metrics chart 9.2.0 / v2.21.0 with its VMServiceScrape, and
  the core scrapes: kubelet + cAdvisor VMNodeScrapes over HTTPS verified
  against the service-account CA (`nodes/metrics` RBAC comes from the
  operator's VMAgent ClusterRole), kube-apiserver via the default
  `kubernetes` Service, the VM components' own metrics (serviceMonitor and
  auto-created self-scrapes), and one cluster-wide VMPodScrape for
  `prometheus.io/scrape`, `/port` and `/path` annotations. Kept as two apps
  so deleting the CRs never strands finalizers without the operator. Argo
  CD 3.6.3 has a built-in wildcard health check for all
  `operator.victoriametrics.com` kinds (`status.updateStatus`), so
  `argocd.nix` needs no custom Lua. Query pod logs after a merge with
  `{kubernetes.pod_namespace="argocd", kubernetes.pod_node_name="hellebore0"}`
  (or `* | stats by (kubernetes.pod_namespace) count() rows` for volume). Grafana
  (INFRA-7), host push (INFRA-9/10/11), UPS (INFRA-12), per-app monitors
  (INFRA-13), alerting (INFRA-14) and Kubernetes Events are separate tickets.
- **Host telemetry ingest** (`modules/kubernetes/apps/victoria-metrics.nix`,
  INFRA-9): a write-only VMAuth (`ingest`, 2 replicas spread over nodes) at
  `ingest.lan.shamrock.systems` (`ipam ... loadBalancers.addresses.ingest`,
  `10.246.0.15` / `::15`), its Service a LoadBalancer with
  `externalTrafficPolicy: Local` and `lbipam.cilium.io/ips`, announced over
  BGP like every load balancer. Its unauthorized-user route map forwards only
  `/api/v1/write` and `/api/v1/import/prometheus` to VMSingle and
  `/insert/journald/.*` to VLSingle (no read paths, no `/insert/jsonline`,
  no admin). A CiliumNetworkPolicy built from IPAM admits writes only from
  greennet's transit address, dandelion0's VLAN-30 static, the hellebore
  nodes (entities `host` and `remote-node`), the `agents` and `ci` VM pods
  and kubelet probes (plus the VMAgent that scrapes its `/metrics`, which
  arrives on HBONE 15008 in the ambient namespace); greennet serves the name
  with an A/AAAA record. Hosts use the IP from IPAM, not the name.
- **Adding a node**: IPAM statics on 30/40/50 and a `serverPorts` trunk +
  storage port, append it to `nodes`, add its age key to the
  `secrets/clusters/hellebore.yaml` rule and rekey. etcd membership is
  manual: `etcdctl member add <name> --peer-urls=https://<node ip>:2380`
  on a running member first, then start the new node with
  `services.etcd.initialClusterState = "existing"`. Build the node's system
  before the member add, so the switch follows within a minute (a 3-member
  cluster with the new member not yet started is one failure from losing
  quorum). On the joining switch, `kubernetes-bootstrap` fails once against
  the new API server (`informer-sync` not ready yet) and nixos-rebuild exits
  4; it retries and succeeds within seconds (hellebore2, 2026-12-02).

### Services

| Service | Runs on | Reached by | File |
|---|---|---|---|
| Router: Kea, bind+RPZ, chrony, FRR, nftables, ZTP nginx | greennet | internal networks | `modules/aspects/router/*` |
| Home Assistant OS (VM) | greennet incus | `ha.greencappuccino.net` via a tunnel (connector is an HAOS add-on), RPZ shortcut inside; mTLS client certs | `services/home-assistant/`, `incus.nix`, `modules/tofu/cloudflare/_terranix/mtls.nix` |
| SLZB-MR3U coordinator tunnel | greennet `wg0` ↔ device | WireGuard; only HA may reach the radios | `services/slzb-mr3u.nix` |
| UPS monitoring (NUT) | NUT Pis; greennet terminates the network | `shamrock-power`, tcp/3493 from HA and server VLANs | `nut-node.nix`, `services/shamrock-power.nix` |
| LLM inference: LiteLLM in front of Strata (Flash-Next, all three P40s, 512K) and llama.cpp Qwen4-35B-A3B (P4000, 32K, MoE cache + BF16 engram + MTP), both at boot, plus by-hand llama.cpp units (Qwen3.5-9B, DeepSeek-V4.1-Flash, Inkling-2-Mini among them) | dandelion0 | `http://llm.lan.shamrock.systems:8080/v1`, bearer key, pick by model name. Backends are on localhost. By-hand units take over the port or cards of the default holding them | `services/llm-gateway.nix`, `services/llama-server.nix`, `services/strata-server.nix` |
| dandelion0 SSH | dandelion0 | `dandelion0.shamrock.systems` via a tunnel behind Cloudflare Access | `dandelion0.nix` |
| Herdr coding-agent VM (`herdr-core`, `claude`, `agy`, `pi`, `opencode`); a MicroVM on dandelion0 until 2026-12 | hellebore cluster, KubeVirt VM in namespace `agents` | `herdr.lan.shamrock.systems` (LB `10.246.0.13`, the operator's `herdr-lan` alias), from home or over WARP; `herdr-desktop` connects over SSH | `modules/hosts/herdr/` (the platform: secrets, home disk, network policy), `services/herdr/` (`_guest.nix` the VM itself) |
| Kubernetes `hellebore` cluster (etcd, control plane, kubelet, Cilium, Istio ambient, CoreDNS, Argo CD) | hellebore0, hellebore1, hellebore2 | `api.hellebore.lan.shamrock.systems` (BGP-announced ClusterIP), each node's `:6443` | `modules/kubernetes/` |
| Public ingress for `hellebore` (cloudflared connectors → Istio Gateway) | hellebore cluster, namespace `cloudflared` | `<app>.shamrock.systems` via the `hellebore` tunnel; check with `canary.shamrock.systems` | `modules/kubernetes/apps/cloudflared.nix`, `canary.nix` |
| PostgreSQL operator (CloudNativePG) | hellebore cluster, namespace `cnpg-system` | CNPG `Cluster` objects in each app's namespace | `modules/kubernetes/apps/cnpg.nix` |
| Nix binary cache (attic) for day-2 Nix images and CI builds | hellebore cluster, namespace `nix-cache` | nodes, herdr, nixbot: `http://10.246.0.12/hellebore`; pushed by `just k8s render` / `just k8s cache-push` and nixbot | `modules/kubernetes/apps/nix-cache.nix` |
| Keycloak (IdP: passkey logins behind Access, Kubernetes workload identity) | hellebore cluster, namespace `keycloak` | `id.shamrock.systems` via the `hellebore` tunnel, realm `shamrock` only; workloads use the in-cluster Service | `modules/kubernetes/apps/keycloak.nix`, `_workload-identity.nix` |
| Argo CD (day-2 apps for `hellebore`) | hellebore cluster, namespace `argocd` | syncs the `manifests` branch, on push through `argocd.shamrock.systems/api/webhook` (GitHub, Access bypass, HMAC-verified; the only public path); the UI is port-forward only: `kubectl -n argocd port-forward svc/argocd-server 8080:80` | `modules/kubernetes/apps/argocd.nix` |
| Ceph (Rook): RBD, CephFS `hellebore` and `dandelion`, object store `shamrock` | hellebore cluster, namespace `rook-ceph`, on the HGST disks over `shamrock-storage` | StorageClasses in the cluster; `/ceph` on dandelion0; `https://s3.shamrock.systems` (RPZ to the load balancer inside; the `hellebore` tunnel outside, path-style only, no cache, `/admin` blocked); dashboard by `kubectl -n rook-ceph port-forward svc/rook-ceph-mgr-dashboard 7000` | `modules/kubernetes/apps/rook-ceph.nix`, `services/cephfs-dandelion.nix` |
| cert-manager (`letsencrypt` ClusterIssuer, DNS-01) | hellebore cluster, namespace `cert-manager` | Certificates in the cluster | `modules/kubernetes/apps/cert-manager.nix` |
| KubeVirt + CDI (VMs, their disks; Keycloak identity for VMs) | hellebore cluster, namespaces `kubevirt`, `cdi`, VMs in their own | `virtctl` through the API server; VMs exposed by Services | `modules/kubernetes/apps/kubevirt.nix`, `virtctl.nix` |
| nixbot (CI: builds `checks` on every PR and push to main, reports GitHub check runs as the Shamrock CI app, pushes to attic; on main, effects: the day-2 render into `manifests`, and `deploy-<host>` for hosts with the `deploy-target` aspect (vm-canary, the cloud VMs, dandelion0, the hellebores, the NUT Pis, herdr; nixbot itself by a switch it schedules for once CI is idle; `tofu-apply-cloudflare`, `deploy-easysmart`, `deploy-arista` and `deploy-greennet`, which ask grants for approval where a change needs one; greennet's deploy user accepts only `greennet-approved`, a certificate only that approval can get), logging in with 10-minute OpenBao deploy certificates (`keys.deployCa`; the static `keys.nixbotDeploy` was retired on 2026-12-10, so deploys need OpenBao up)) | hellebore cluster, KubeVirt VM in namespace `ci`; builds offload to hellebore0-2 as `nix-builder` | `nixbot.shamrock.systems` via the `hellebore` tunnel, behind Access (operator), except `/webhooks/github`; login with Keycloak | `modules/hosts/nixbot/`, `modules/kubernetes/apps/nixbot.nix`, `modules/aspects/nix-builder.nix`, `modules/ci/` |
| metrics-server (`metrics.k8s.io`, TLS verified both ways: kubelets against the cluster CA, the APIService through cert-manager's cainjector) | hellebore cluster, namespace `kube-system` | `kubectl top`, HPAs (istiod's) | `modules/kubernetes/apps/metrics-server.nix` |
| VictoriaMetrics monitoring core (operator v0.76.0 with prometheus-operator CRDs, VMSingle metrics 90d/50Gi, VLSingle logs 30d/50Gi, VMAgent in-cluster scraping, VLAgent pod-log DaemonSet to VLSingle, kube-state-metrics v2.21.0, write-only VMAuth ingest `ingest` 2 replicas at `ingest.lan.shamrock.systems`) | hellebore cluster, namespace `monitoring` | in-cluster scrapes (kubelet/cAdvisor, kube-apiserver, kube-state-metrics, VM components, VMAuth) and `prometheus.io/*` annotated pods; pod logs from every node in VLSingle (`{kubernetes.pod_namespace="argocd"}` in LogsQL); vmui and API by `kubectl -n monitoring port-forward svc/vmsingle-hellebore 8428` (and `svc/vlsingle-hellebore 9428` for VictoriaLogs); remote write `http://vmsingle-hellebore.monitoring.svc:8428/api/v1/write`, log write `http://vlsingle-hellebore.monitoring.svc:9428/insert/native`; hosts push metrics to `http://10.246.0.15/api/v1/write` (also `/api/v1/import/prometheus`) and journals to `http://10.246.0.15:80/insert/journald` (journal-upload adds `/upload`) through the write-only VMAuth, admitted only from greennet's transit address, dandelion0's VLAN-30 static, the hellebore nodes, the `agents`/`ci` VM pods and kubelet probes | `modules/kubernetes/apps/victoria-metrics.nix` |
| Agent internal access (`wg-herdr`, `agent-ro`, `agent-jump`, Tier 2 SSH CA) | greennet (hub/bastion), dandelion0, NUT Pis | `herdr` (`172.27.67.2`) ↔ `greennet` (`172.27.67.1`) WireGuard overlay; zero L3 forwarding off `wg-herdr`; `agent-ro` read-only + `just agent-grant` short-lived CA certs | `services/wg-herdr.nix`, `agent-access.nix`, `services/herdr/` |
| NanoKVM MCP reverse proxy | greennet (`172.27.67.1:8090`, `wg-herdr` only) | `http://172.27.67.1:8090/<target>/mcp` from `herdr`; injects sops Bearer key upstream to `shamrock-mgmt`, filters tools, logs calls | `services/nanokvm-mcp-proxy.nix` |
| greennet Cloudflare tunnel + WARP routing (`ipam.warp`) | greennet | WARP client enrolled through the `warp` Access app; split tunnel includes only the WARP targets, `lan.*` names resolved by greennet | `services/greennet-tunnel.nix`, `router/firewall.nix` |
| Agent grants (agents ask for Tier 2 SSH or cluster-admin; the operator approves from any browser after a passkey login; OpenBao signs with the operator's own token) | hellebore cluster, namespace `grants` | UI `grants.shamrock.systems` via the `hellebore` tunnel, behind Access (operator); agent API in-cluster only (`herdr-grant` on herdr) | `modules/kubernetes/apps/grants.nix` |
| OpenBao (secrets and identity; unsealed by the nodes' TPMs) | hellebore cluster, namespace `openbao`; `openbao-unseal.service` on hellebore0-2 | `https://bao.lan.shamrock.systems` from home, WARP and the cluster | `modules/kubernetes/apps/openbao.nix` |
| Transit Tracker API (+ Postgres, Valkey) | hellebore cluster, namespace `transit-tracker` | `transit-tracker.greencappuccino.net` via the `hellebore` tunnel | `modules/kubernetes/apps/transit-tracker.nix` |
| Off-site Home Assistant (not ours to run) | elsewhere | `ha.kerria.dev` via a tunnel, with mTLS | `modules/tofu/cloudflare/_terranix/records/home-assistant-kerria.nix` |
| Email routing, GitHub Pages, SendGrid, site verification, Minecraft records | Cloudflare | DNS only | `modules/tofu/cloudflare/_terranix/records/*` |

---

## Workflows

Everything is a `just` recipe. Read the comment above a recipe before running
it.

| Task | Recipe |
|---|---|
| Evaluate everything | `just check` (`nix flake check`) |
| Build / try / deploy a host (builds on the target) | `just build <h>`, `just test <h>` (a reboot reverts it), `just switch <h>` |
| Deploy to a host with no internet | `just offline-test <h>`, `just offline-switch <h>` |
| NUT Pis | `just pi-image <h>` (first flash), `just pi-switch <h>` |
| Arista | `just arista diff`, then `just arista apply` (commit timer auto-reverts if verification fails); or CI's `deploy-arista` on merge, once approved at the `grants.shamrock.systems/r/<id>` link it posts (also "Run now", schedule `manual`) |
| TL-SG1024DE | `just easysmart diff`, then `just easysmart apply`; or CI's `deploy-easysmart` on merge, once approved at the `grants.shamrock.systems/r/<id>` link it posts (also "Run now", schedule `manual`). Never `--cut-uplink` from CI |
| CI's manual deploys (reruns of the approved ones) | A repository admin in nixbot: "Run now" on the repository's Effects page, schedule `manual`, effect `deploy-greennet`, `deploy-arista`, `deploy-easysmart` or `tofu-apply-cloudflare`, which then ask for approval as on merge; or `nbo schedule run manual deploy-<name> -f` with an admin API token. Deploys main's head, waits for any running deploy, and the outcome is in the run's log. Agents can't start them. |
| OpenTofu (Cloudflare, OpenBao) | `just tofu plan <cloudflare\|openbao>`, then `just tofu apply <stack>` (openbao: after `bao login -method=oidc`, operator only). There is deliberately no destroy recipe. State: `s3://tofu-state/<stack>/terraform.tfstate` with S3 locking and OpenTofu encryption; keys and passphrase in `secrets/tofu.yaml` (`just tofu state-setup`, once; `just tofu migrate <stack>` moved each local state; `just tofu ci-setup` wires CI's read-only access into OpenBao). |
| Secrets | `just secrets-edit <path>`, `secrets-show`, `secrets-host-keys`, `secrets-rekey` |
| Home Assistant VM | `just ha-provision` (one time), `ha-shell`, `ha-console`, `ha-status` |
| mTLS client certs | `just mtls key`, commit the CSR, `just tofu apply cloudflare`, `just mtls p12` |
| Agent Tier 2 SSH grant | the agent runs `herdr-grant ssh <host>` and passes on a `grants.shamrock.systems/r/<id>` link: open it, log in, approve. Break-glass from hawthorn: `just agent-grant <host> [ttl=30m]`, `just agent-revoke <host>` |
| Agent Kubernetes admin grant | the same with `herdr-grant k8s`. Break-glass: `just k8s agent-grant [ttl=30m] [cluster]`, `just k8s agent-revoke [cluster]` |
| Kubernetes PKI and kubeconfigs | `just k8s pki-init [cluster]` (once), `just k8s kubeconfig <name>`, `just k8s agent-kubeconfig` |
| OpenBao unseal shares, root token, operator login | `just bao init` (once), `just bao rekey` (then bump `unsealGeneration`), `just bao unseal`, `just bao root` (break-glass subshell), `just bao bootstrap`: operator workstation only |
| Kubernetes day-2 apps (Argo CD) | add the app aspect to the cluster's aspect and open a PR; once merged, CI renders it into `manifests`. By hand: `just k8s render [cluster]` (`--dry-run` to see the diff; a real render first pushes the environment's Nix images to the cluster's cache) |
| Push day-2 Nix images to the cluster's cache | `just k8s cache-push [cluster]` |
| CI (nixbot) | open a PR: nixbot posts a check run per `checks` attribute. Run the same set locally with `nix flake check`, or one with `nix build .#checks.x86_64-linux.<name>` |
| Inspect generated configs | `nix build .#arista-startup-config`, `nix build .#easysmart-config`, `nix build .#tofu-cloudflare.config`, `nix eval .#ipam...` |

### Checklists

- **New host:** add it to `modules/hosts.nix` (pick a platform aspect; set
  `stateVersion` to the installer's release), add its aspect
  `modules/hosts/<h>/<h>.nix` and its `_hardware-configuration.nix` beside it,
  add it to `hosts` (or `pis`) in the `justfile`, then `just secrets-host-keys`, paste the key into `.sops.yaml`,
  add a `secrets/hosts/<h>.yaml` creation rule, and run `just secrets-rekey`.
- **New KubeVirt VM** (`modules/aspects/kubevirt-guest.nix`): a host in
  `modules/hosts.nix` with a `kubevirt` attr (cluster, namespace, cores,
  memory, disk, optional `identity`) and an aspect including
  `den.aspects.kubevirt-guest` (and `agent-ro`); merge it (CI renders it;
  its VirtualMachine waits for an upload), `just k8s vm-install <vm>`,
  then `just k8s vm-host-key <vm>` into `.sops.yaml` and
  `just secrets-rekey`. Changes after that: `just k8s vm-switch <vm>`.
  Removing it from hosts.nix leaves the VM (and its disk) running: delete
  it by hand.
- **New NUT node:** all of the above, plus a `ups` attr in `hosts.nix`, a
  `members` or `peers` entry in `ipam.networks.shamrock-power`, an SD image
  output and a `pis` entry in the `justfile`. See `nut-node.nix`, which also
  holds the SD image outputs.
- **New secret:** `just secrets-edit hosts/<h>.yaml` (per-host is the default;
  use `common.yaml` only if every host needs it), then declare it in the
  aspect that uses it. See the header of `modules/aspects/sops.nix`.
- **New service:** one file in `modules/aspects/services/` with its `nixos`,
  `dns` and `cloudflare` parts, included from the host's aspect. Open any port
  in that host's firewall, and in greennet's `router/firewall.nix` if traffic
  crosses greennet.
- **New address or device:** IPAM first. Never hard-code an address that IPAM
  could provide.

---

## Conventions

- **Comments explain why.** Every file opens with a header saying what it is
  for, what was decided and why, and what was tried and rejected, with
  measurements and dates where they matter. Keep doing this. Update comments
  when the code under them changes.
- **One home per fact.** Addresses and ports go in IPAM, SSH keys in `keys/`,
  age recipients in `.sops.yaml`, zone ids in `modules/tofu/cloudflare/_zones.nix`.
  Derive from these instead of copying.
- **Secrets never enter the Nix store.** Pass the service a `/run/secrets/...`
  path; use `sops.templates` for config files that need the value inline, or
  `LoadCredential` for `DynamicUser` units. Never `builtins.readFile` a secret.
  Never write decrypted output to a file in the repo (`.gitignore` catches
  `*.dec` / `*.plain`, but don't rely on it).
- **`stateVersion` is never bumped.**
- **Remote login shell is nushell for `shamrock`, POSIX `bash` for `agent-ro`.**
  Commands run over ssh as `shamrock` (`<host>-ops`) should print one plain
  line (`ls` in nushell prints a table, not paths; wrap POSIX pipelines in
  `bash -c '...'`). Tier 0 `agent-ro` (`ssh <host>` from `herdr`) uses `bash`.
- **Format** Nix with `nixfmt`.
- **Commits:** an imperative subject that states the outcome ("Serve
  dandelion0's llama.cpp API on one port, with a key, to the LAN"), and a
  wrapped body explaining why. Match `git log`.
- **Open a pull request** for finished work; never push to `main`. Push
  a topic branch and open a PR against `main` (`gh pr create`) without
  being asked, with the commit message's why in its body. The operator
  reviews and merges. Nothing enforces this: the repository is private on
  GitHub Free, which has no branch protection, so it rests on trust
  (operator's call, 2026-12-04). Treat `main` as protected anyway. The
  operator deploys from hawthorn, which pulls `main` from GitHub, so a
  change is only deployable once its PR is merged; say so when a deploy is
  waiting on one. Rebase the branch onto `origin/main` before pushing and
  force-push only your own unmerged topic branch (`--force-with-lease`),
  never `main` or anyone else's branch. Push after `nix eval` or
  `just build` succeeds, never with a secret or decrypted output in the
  diff. The one other branch agents push is `manifests`, through
  `just k8s render`, which needs the operator's OK (below).
  **A push to main is a deploy:** CI renders it into `manifests` and Argo
  CD applies it, and host deploys from CI are coming (plan P5). Accepted
  until the repository goes public and gets branch protection (operator's
  call, 2026-12-07); one more reason never to push `main`.

---

## Operating from inside the `herdr` VM

Coding agents inside `herdr` (a KubeVirt VM on hellebore, namespace
`agents`; `172.27.67.2` on `wg-herdr`) reach the estate exclusively over
`wg-herdr` to `greennet` (`172.27.67.1`). Its CiliumNetworkPolicy
(`kubevirt.network` in `modules/hosts.nix`) drops direct traffic to
private networks except greennet's WireGuard port, dandelion0's
LiteLLM and the cluster's Nix cache (substitute only), and `greennet` drops all L3 forwarding off `wg-herdr` — never
connect to other `10.*` addresses directly from `herdr`.

### 1. Tier 0 — Always-on read-only SSH (`agent-ro`, POSIX `bash`)

Pre-configured in `~/.ssh/config.d/herdr-agents.conf` (using
`/run/secrets/ssh-agent-key` and `ProxyJump agent-jump-greennet` for rack
hosts):

| Command | Target | `sudo agent-diag <subcommand>` |
|---|---|---|
| `ssh greennet` | `172.27.67.1` (`wg-herdr`) | `network`, `sockets`, `failed`, `nft`, `bgp`, `wg`, `leases`, `incus` |
| `ssh dandelion0` | `10.30.0.10` (via `agent-jump`) | `network`, `sockets`, `failed`, `nft`, `smart`, `gpus`, `disks` |
| `ssh hellebore0` | `10.30.0.20` (via `agent-jump`) | `network`, `sockets`, `failed`, `disks` |
| `ssh hellebore1` | `10.30.0.21` (via `agent-jump`) | `network`, `sockets`, `failed`, `disks` |
| `ssh hellebore2` | `10.30.0.22` (via `agent-jump`) | `network`, `sockets`, `failed`, `disks` |
| `ssh nut-office` | `10.62.0.10` (via `agent-jump`) | `network`, `sockets`, `failed`, `ups`, `usb` |
| `ssh nut-rack-2200` | `10.62.0.11` (via `agent-jump`) | `network`, `sockets`, `failed`, `ups`, `usb` |
| `ssh nut-rack-1500` | `10.62.0.12` (via `agent-jump`) | `network`, `sockets`, `failed`, `ups`, `usb` |

- `agent-ro` is in `systemd-journal`: `journalctl -u <unit> -n 100 --no-pager`
  and `systemctl status <unit>` work directly without `sudo`.
- `sudo agent-diag <subcommand>` is the only `NOPASSWD` sudo command for
  `agent-ro`. It takes fixed subcommands with no flags.
- KubeVirt VMs with `agent-ro` (nixbot, vm-canary) have no alias: reach
  them through the API server, e.g. `ssh -o ProxyCommand="$(nix build
  --no-link --print-out-paths .#virtctl)/bin/virtctl port-forward -n ci
  --stdio=true vmi/nixbot 22" -o HostKeyAlias=nixbot -i
  /run/secrets/ssh-agent-key agent-ro@nixbot`. On nixbot, `sudo agent-diag
  effects` prints the newest effect runs' logs (`effects <run>`: one
  run's whole log), `builds` the newest build's attribute logs (`builds
  <build>`: that build's), and `logs` lists every log file with its size
  and time (all under its 0700 state directory otherwise).

### 2. Tier 2 — Time-bounded elevated SSH (`<host>-ops`, `shamrock` / `wheel`, `nushell`)

- Aliases: `ssh greennet-ops`, `ssh dandelion0-ops`, `ssh hellebore0-ops`,
  `ssh hellebore1-ops`, `ssh hellebore2-ops`, `ssh nut-office-ops`, `ssh nut-rack-2200-ops`,
  `ssh nut-rack-1500-ops` (using `~/.ssh/certs/<host>-cert.pub`).
- Requires a short-lived, single-host certificate. Ask for one with
  `herdr-grant ssh <host> --ttl 30m --reason "<what and why>"`: it prints a
  `https://grants.shamrock.systems/r/<id>` link for the operator, waits
  for the approval and installs the certificate
  (`modules/kubernetes/apps/grants.nix`; OpenBao's `ssh-agent` CA,
  `keys.agentCaOpenbao`). The operator can also mint one on `hawthorn`:
  `just agent-grant <host> [ttl=30m]` (revoke early with
  `just agent-revoke <host>`). A certificate minted for `dandelion0` is
  rejected on `greennet` and every other host.
- Authenticates as `shamrock` (`wheel`, passwordless `sudo`), whose login shell
  is **nushell**.

### 3. NanoKVM MCP reverse proxy (`http://172.27.67.1:8090`)

- Health & configured targets: `curl -s http://172.27.67.1:8090/healthz`
- `dandelion0` NanoKVM Full MCP endpoint (Streamable HTTP JSON-RPC 2.0):
  `http://172.27.67.1:8090/dandelion0/mcp`
  - Pre-registered as MCP server `nanokvm-dandelion0` in `~/.gemini/config/mcp_config.json`
    (`agy`) and `~/.claude.json` (`claude`).
  - `greennet` injects the Bearer API key from `sops` and logs every tool call
    to `journald`.
  - Tools: `cube_screenshot`, `cube_click_mouse`, `cube_move_mouse`,
    `cube_press_keys`, `cube_scroll_mouse`, `cube_type_text`.
- `hellebore0` NanoKVM PCIe MCP endpoint (same tools, key injection and
  logging): `http://172.27.67.1:8090/hellebore0/mcp`, pre-registered as MCP
  server `nanokvm-hellebore0` in `agy`, `claude`, `opencode` and `pi`
  (`~/.pi/agent/mcp.json`, deferred exposure: load the tools with `tool_search`).
- `hellebore1` NanoKVM PCIe MCP endpoint (same again):
  `http://172.27.67.1:8090/hellebore1/mcp`, pre-registered as MCP server
  `nanokvm-hellebore1`.
- `hellebore2` NanoKVM PCIe MCP endpoint (same again):
  `http://172.27.67.1:8090/hellebore2/mcp`, pre-registered as MCP server
  `nanokvm-hellebore2`.

### 4. Kubernetes API

- `KUBECONFIG` lists `/run/secrets/kubeconfig-<cluster>` (group
  `shamrock:agents`, read-only: no Secrets, exec, port-forward or VM
  console), then `~/.kube/<cluster>-admin.yaml`, the cluster-admin grant
  `herdr-grant k8s` installs once the operator approves it (or the
  operator pushes with `just k8s agent-grant [ttl=30m] [cluster]`)
  (used as `kubectl --context shamrock-agents-admin@<cluster>`, valid
  only until its TTL). Each points at `https://127.0.0.1:6443`. The `k8s-api-forward` user unit keeps
  `ssh k8s-<cluster>` (the announced API ClusterIP, for the first cluster by
  name) holding that port, so `kubectl` works with no setup. For one node's
  API server (bootstrapping): `systemctl --user stop k8s-api-forward`, then
  `ssh -f k8s-<cluster>-<node>`; start the unit again after.
  `agent-jump`'s `PermitOpen` allows exactly these targets.

### 5. Local LLM gateway (`dandelion0` LiteLLM)

- OpenAI-compatible endpoint: `http://10.30.0.10:8080/v1`
- Bearer token file: `/run/secrets/llm-api-key`
- Models: `Qwen3.8-Flash-Next-UD-IQ4_XS-Strata` (3× Tesla P40,
  512K; one request at a time, so parallel agents queue) and
  `Qwen4-35B-A3B-UD-Q4_K_XL` (Quadro P4000, 32K, MoE cache + BF16 engram
  + MTP) are up by default. The operator's by-hand models
  (Qwen3.5-9B on the P4000, DeepSeek-V4.1-Flash-1214, Inkling-2-Mini, the
  Qwen3.8-27B units) are listed but run only when started, which stops the
  default holding their cards (Qwen4 on the P4000 runs beside Strata).
- Hosted models (Claude, Antigravity, OpenCode Go) and the rules for
  using them are in the global guide's "Coding Agents & Hosted Models"
  section (`herdrGlobalAgentDoc` in `services/herdr/_agents.nix`).

### 6. What stays on the operator workstation (`hawthorn`)

- Operator `sops` age key (`~/.config/sops/age/keys.txt`), `keys.shamrock` SSH
  private key, Tier 2 SSH CA private key (`~/.shamrock/ssh-ca/agent-ca`), and
  operator-only secrets (`cloudflare.yaml`, `easysmart.yaml`, `tofu.yaml`).
- `hc` is one-way (`hawthorn → herdr`); agents inside `herdr` cannot initiate
  `hc` connections back to `hawthorn`.

### 6a. herdr's own environment is in this repo

`modules/aspects/services/herdr/`: `_guest.nix` is the VM (packages, git and
gh as the GitHub App, fleet SSH with host keys pinned from
`keys.hostKeys`), `_agents.nix` what the agents are told and configured
with (the global guide, herdr-core templates, model providers, MCP
servers, pi packages, Claude's auto-mode environment, the
`herdr-subagents` skill in `_skills-herdr-subagents/`), and `_home.nix`
how those land in `~`: `herdr-seed-config` rewrites them at every boot.
Change them there, not in `~`: hand edits to managed files and the skill
are overwritten, while keys the flake doesn't own in JSON settings files
are kept. A host whose key changes (a reinstall) needs `keys.hostKeys`
updated, or SSH from herdr refuses it.

### 7. Deploying hosts from `herdr`

With the operator's OK (see the safety rules) and a live Tier 2 grant:

- **Not `just build/test/switch <h>`:** they target the plain alias, which
  from herdr is `agent-ro` (no sudo, not a trusted Nix user). Run the
  recipe's command against the `-ops` alias instead:
  `nixos-rebuild <build|test|switch> --flake .#<h> --target-host <h>-ops
  --build-host <h>-ops --sudo --no-reexec`.
- **NUT Pis can't be deployed from herdr:** `just pi-switch` builds on
  `helianthus-oci-a1flex4-24-000`, which herdr has no alias or grant for.
- **herdr itself** is a KubeVirt VM, deployed by CI on merge with the
  safe switch (health checks in `modules/hosts/herdr/herdr.nix`); by hand,
  `just k8s vm-switch herdr`. Neither restarts it or the agents' sessions.
  A dandelion0 switch no longer touches herdr (it was a MicroVM there
  until 2026-12).
- **nixbot** deploys itself: `deploy-nixbot` schedules the switch, and
  the VM makes it once no build or effect is pending or running
  (`journalctl -u shamrock-self-switch`). A by-hand `just k8s vm-switch
  nixbot` while effects run fails them for good.
- **A detached switch** (when the switch would cut the session driving
  it): realise the system on the host, then
  `sudo systemd-run --unit=<name> --on-active=2min
  --setenv=PATH=/run/current-system/sw/bin:/run/wrappers/bin bash -c
  "nix-env -p /nix/var/nix/profiles/system --set <out> &&
  <out>/bin/switch-to-configuration switch"`. Without the explicit `PATH`
  the transient unit fails with `nix-env: command not found` (2026-12-02).
  Check its result afterwards with `journalctl -u <name>`.

---

## Safety rules for agents

These machines are live, and greennet is the router for the home network.

- **Safe without asking:** reading files, `nix eval`, `nix build`,
  `just check`, `just tofu plan <stack>`, `just arista diff`,
  `just easysmart diff`, `just k8s render --dry-run`, `just build <h>`,
  committing, pushing topic branches and opening PRs (see Conventions).
- **Never:** pushing to `main`, merging your own PR, or approving a PR;
  running `just bao` recipes (OpenBao's shares and root token are the
  operator's, on their workstation).
- **Ask the operator first:** `just test` / `switch` / `offline-*` /
  `pi-switch`, `arista apply`, `easysmart apply`, `tofu apply`,
  `secrets-rekey`, `ha-provision`, `mtls *`, `k8s render` (Argo deploys
  what it pushes), anything that runs `sudo` or `systemctl` on a host, and
  anything that prints decrypted secrets.
- **greennet changes can cut off your own access.** A bad networkd or firewall
  change drops the path you are deploying over. Prefer `just test greennet`,
  which a reboot reverts. The Arista apply has a 5-minute commit timer for
  the same reason.
- **Inference units on dandelion0 conflict.** Starting a by-hand llama unit
  on 8081, or llama-dsv41 (all four cards), or llama-inkling-p40, stops
  Strata; dsv41 and flash-next also stop the P4000's Qwen4, and llama-9b-p4000
  stops Qwen4 only. They may be in use. A switch that changes
  strata-flash-next restarts it: ~2.5 minutes to reload off the NVMe (4-9
  off the HDD).
- **Restarting herdr ends every agent and terminal inside it**
  (`virtctl restart herdr`, a reinstall, a node reboot that can't
  live-migrate it). A drain live-migrates it instead.
- **hellebore0's network change needs the Arista first.** Its internet and
  cluster VLANs moved onto the X540 trunk (Et17). Apply the Arista config
  (Et17 becomes a trunk) before `just test hellebore0`; until then the host
  keeps its old 1G path. The X540 interface renames only take effect at
  boot, so finish with `just switch` and a reboot.
- **Kubernetes builds need their secrets.** A hellebore build fails sops
  validation until `secrets/clusters/hellebore.yaml` holds `pki/` (`just
  k8s pki-init`) and, with `shamrock.kubernetes.argocd.repoKey` on (it is,
  for hellebore), `argocd/repo-key`; a new cluster turns that option on only
  after its deploy key is in sops. A herdr build fails until
  `secrets/hosts/herdr.yaml` holds `kubeconfig-<cluster>` for every
  cluster (`just k8s agent-kubeconfig <cluster>`).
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
- **Planned:** all access to the shamrock side (servers, mgmt, NUT) will move
  behind an ssh jump through greennet, and home → shamrock forwarding will be
  removed. Don't add new paths that depend on home devices reaching those
  networks directly.
