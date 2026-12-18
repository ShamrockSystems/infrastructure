# Architecture and layout

## Layout

The root holds the flake, the data every part of it derives from, `modules/`,
and `docs/` (the topic docs `AGENTS.md` links to; `docs/` is outside
import-tree's reach). Everything that *does* something lives under `modules/`,
grouped by what it acts on, with its helpers and its just recipes beside it.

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
| `modules/aspects/` | den aspects. `base`, `sops`, `dns` apply to every host; `cloud-vm`, `bare-metal`, `kubevirt-guest` are per-host platforms; `nut-node` is a role; `hellebore-node` is what every hellebore shares (disk, network), fed by per-host `hellebore` attrs in `hosts.nix`; `monitoring-agent` pushes node metrics and journald to the cluster ingest endpoint (greennet, dandelion0, the hellebores and the KubeVirt VMs nixbot, vm-canary and herdr; herdr is metrics only; `shamrock.monitoring.agent.enable` and `agent.journal` per host, `shamrock.monitoring.scrapes.<name>` to register local exporters); `shamrock/` is the user and its nushell. |
| `modules/aspects/router/` | greennet's router: networkd, Kea DHCP, nftables firewall, FRR BGP, bind DNS, chrony NTP, Arista ZTP. |
| `modules/aspects/services/` | One file (or directory) per service, holding its NixOS config, DNS records and Cloudflare resources together. `home-assistant/` also holds the one-shot HAOS VM provisioner. |
| `modules/kubernetes/` | `node/`: Kubernetes nodes (containerd + nix-snapshotter, the node's PKI, etcd and the control plane as systemd units, the kubelet, the bootstrap applier, the source-build overlay, per-node facts). `clusters.nix`: clusters as den entities and their nixidy environments. `hellebore.nix`: the cluster's aspect (which apps). `apps/`: one aspect per app (RBAC, Cilium + BGP, CoreDNS, Istio ambient + Gateway API, Argo CD, cert-manager, metrics-server, VictoriaMetrics monitoring core, Grafana, Rook/Ceph, the CSI snapshot controller, KubeVirt and CDI, OpenBao); an app that also needs host config (`rook-ceph-node`, `cert-manager-node`, `openbao-node`) or greennet DNS (`rook-ceph-dns`) carries those as extra aspects in the same file. `_pki-tool.nix`: the operator PKI tool. `k8s.just`. |
| `modules/network/` | Network gear that isn't NixOS. `arista/`: the 7050TX startup-config generator (from IPAM) and its diff/apply deploy tool. `easysmart/`: the TL-SG1024DE VLAN/PVID generator and its deploy tool (Node, over an ssh forward through greennet). Each has its `.just` module. |
| `modules/devshell.nix` | The operator toolchain: sops, age, ssh-to-age, just. |
| `modules/ci/` + `nixbot.toml` | What CI builds: the flake's `checks` (every host's system, the nixidy environments, the Arista config, the Cloudflare stack, nixfmt). nixbot (below) builds them on every same-repository PR and push to main; PRs from forks are ignored (`NIXBOT_IGNORE_FORK_PRS`). |
| `modules/tofu/` | OpenTofu stacks, one per account (`tofu.nix`: the stack option, class registration and wrapper; `tofu.just`). `cloudflare/`: the stack declaration, `_zones.nix`/`_account.nix`, and `_terranix/` (provider, IdPs, WAF, mTLS, and `records/` grouped by purpose). `cloudflare/mtls/`: the client-cert tool, `mtls.just`, and the committed CSRs under `csr/<zone>/`. Private keys never are. `openbao/`: the OpenBao stack (provider, auth methods). |
| `.tofu/<stack>/` | Gitignored OpenTofu workdir: provider cache, the symlinked config and backend, plaintext state backups taken after each apply. The state itself is in the cluster's object store (`s3://tofu-state/<stack>/`, encrypted by OpenTofu; `modules/tofu/tofu.nix`). Not a source of anything. |

Files and directories under `modules/` whose name starts with `_` are skipped
by import-tree: they are plain Nix (helpers, generators, hardware scans)
imported by the module beside them. Every flake package is defined in the
module next to the code it builds; there is no central outputs file.

## den aspects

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

## Custom classes: one aspect, several kinds of consequence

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

## IPAM is the source of truth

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

## Routing and policy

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

## Public access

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
