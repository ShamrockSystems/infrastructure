# Shamrock infrastructure

The Shamrock estate as one Nix flake: NixOS hosts (home router, GPU server,
cloud VMs, Raspberry Pi UPS monitors), the configs of two switches, Cloudflare
(DNS, tunnels, Access, mTLS) via terranix/OpenTofu, and sops-encrypted git
secrets.

This file is a map: where facts live, not a copy. Where it and the code
disagree, code wins; update it. Read each file's header (*why*) before
changing. `CLAUDE.md` symlinks here. Edit `AGENTS.md`.

## Layout

Root: `flake.nix`; shared data `ipam/default.nix` (address plan),
`keys/default.nix`, `secrets/` + `.sops.yaml`, `reference/`, `justfile`; and
`modules/`: `den.nix`, `hosts.nix` + `hosts/<name>/`, `aspects/` (`router/`,
`services/`), `kubernetes/` (`node/`, `clusters.nix`, `hellebore.nix`,
`apps/`, `k8s.just`), `network/` (`arista/`, `easysmart/`), `tofu/`
(`cloudflare/`, `openbao/`), `ci/` + `nixbot.toml`, `devshell.nix`.
`_`-prefixed files are import-tree helpers; packages sit beside code.
`.tofu/<stack>/` is gitignored; `docs/` holds topic docs, outside import-tree.

## Architecture

- **den aspects:** `modules/` is den modules via import-tree; hosts are in
  `modules/hosts.nix`. Repo data comes as module args (`{ ipam, keys, secrets }`),
  never imports. Fleet config is on `den.schema.host.includes`; platform config
  is opt-in.
- **Custom classes:** one aspect has many consequences: OpenTofu stack classes
  (`cloudflare`, `openbao`), `k8s-bootstrap`/`k8s` nixidy manifests at each
  cluster, `dns` records on greennet.
- **IPAM is the source of truth:** it generates router, switch, DNS and clock
  config; lookups throw on missing names. VLAN *N* is `10.N.0.0/16` and
  `fd91:c924:a9ee:N::/64`.
- **Routing:** greennet borders home/mgmt/oob/power/swmgmt; the Arista routes
  server VLANs 30/40/50 and peers eBGP. "No internet" is `router/firewall.nix`,
  not routing.
- **Public access:** terranix declares Cloudflare tunnels (token only); the
  cluster has its own. Access uses the operator policy and Keycloak;
  greennet's tunnel carries WARP (`ipam.warp.targets`).

## Conventions

- **Comments explain why.** Every file header says what it is for,
  decisions/why, tried/rejected, dates/measurements; keep it current.
- **One home per fact.** Addresses/ports in IPAM, keys in `keys/`, age
  recipients in `.sops.yaml`, zone ids in `modules/tofu/cloudflare/_zones.nix`;
  derive, don't copy.
- **Secrets never enter the Nix store.** Pass `/run/secrets/...`;
  `sops.templates` inline, `LoadCredential` for `DynamicUser`. Never
  `builtins.readFile` a secret or leave decrypted output in the repo
  (`.gitignore` catches `*.dec`/`*.plain`; don't rely).
- **`stateVersion` is never bumped.** Format Nix with `nixfmt`.
- **Remote login shell:** `shamrock` (`<host>-ops`) uses `nushell` (`ls` is a
  table; wrap POSIX pipelines in `bash -c '...'`); `agent-ro` (`ssh <host>`)
  uses POSIX `bash`. ssh commands print one plain line.
- **Public repository and protected branches.** The repository is public:
  nothing sensitive in commits, docs, issues or PR bodies. `main` and
  `manifests` are enforced protected branches (GitHub rulesets, applied by
  the operator, not this repo). Merges to `main` go only through the merge
  queue after the operator's approval, as normal merge commits, with no
  bypass actors; the `shamrock-agents` app is not a bypass actor, cannot edit
  protections and cannot approve. nixbot builds same-repo PRs automatically
  and ignores fork PRs.
- **Commits:** imperative subject stating the outcome, wrapped body explaining
  why; match `git log`.
- **PRs:** open one for finished work without asking, with the commit's why;
  never push to `main`, merge, enqueue, arm, approve, or bypass protections:
  the Projects runner arms reviewed PRs, the operator approves, the merge
  queue merges; changes deploy once merged—say so while a deploy waits.
  Rebase onto `origin/main` before pushing; force-push only your own unmerged
  topic branch (`--force-with-lease`), never `main` or others'. Push after
  `nix eval` or `just build` succeeds, never secrets or decrypted output.
  Agents also push `manifests` via `just k8s render` with the operator's OK.
  **A push to main is a deploy:** CI renders `manifests`, Argo CD applies it,
  host deploys are coming—one more reason never to push `main`.
- **Stacked PRs:** default is one PR against `main` and hard `depends_on`;
  opt-in `stack_dependency` (chain ≤ 3) and the unstack/rollback runbook live
  in `docs/workflows.md`. One PR per layer, operator approves every layer,
  agents never merge/enqueue/arm/approve, linking is runner/operator-owned
  via `gh stack`, stacked conflicts stay manual (`conflicts_manual`: Rebase
  stack or `gh stack rebase`/`push`); fail closed when unsure.

## Safety rules for agents

These machines are live, and greennet is the router for the home network.

- **Safe without asking:** reading files, `nix eval`, `nix build`,
  `just check`, `just tofu plan <stack>`, `just arista diff`,
  `just easysmart diff`, `just k8s render --dry-run`, `just build <h>`,
  committing, pushing topic branches and opening PRs (see Conventions).
- **Never:** pushing to `main`, merging, enqueuing, arming or approving a PR,
  or bypassing branch protections; running `just bao` recipes (OpenBao's
  shares and root token are the operator's, on their workstation).
- **Ask the operator first:** `just test` / `switch` / `offline-*` /
  `pi-switch`, `arista apply`, `easysmart apply`, `tofu apply`,
  `secrets-rekey`, `ha-provision`, `mtls *`, `k8s render` (Argo deploys
  what it pushes), anything that runs `sudo` or `systemctl` on a host, and
  anything that prints decrypted secrets.

### Hazard index

- greennet cut-off -> `docs/estate/greennet.md`
- Arista fans 38% -> `docs/estate/switches.md`
- Ceph network/data/EC redundancy -> `docs/kubernetes/storage.md`
- dandelion0 inference conflicts -> `docs/estate/dandelion0.md`
- hellebore0 Arista-first -> `docs/estate/hellebore.md`
- restarting herdr ends sessions -> `docs/workflows.md`
- Kubernetes/herdr build secrets -> `docs/kubernetes/identity-and-secrets.md`

## Verification

`just check` (`nix flake check`); on herdr (no aarch64 builder)
`just check-agent [checks...]`; one: `nix build .#checks.x86_64-linux.<name>`.
`nixfmt` formats; its check covers all files. Projects: `just projects test
[packages]` (gofmt, vet, tests on a throwaway PostgreSQL) and
`just projects web-check`.

## Docs index

- `docs/architecture.md` — architecture
- `docs/networks.md` — VLANs, MTU, IPv6
- `docs/estate/greennet.md` — router, cut-off
- `docs/estate/switches.md` — switches, fans
- `docs/estate/dandelion0.md` — GPU node
- `docs/estate/hellebore.md` — compute nodes, Arista-first
- `docs/estate/rack.md` — rack, patch panel
- `docs/estate/small-hosts.md` — Pis, home, cloud, TODO
- `docs/kubernetes/cluster.md` — cluster, CNI, Istio, Argo
- `docs/kubernetes/storage.md` — Rook/Ceph, CephFS, S3
- `docs/kubernetes/identity-and-secrets.md` — Keycloak, PKI, admin, OpenBao
- `docs/kubernetes/platform.md` — PostgreSQL, cache, KubeVirt, monitoring
- `docs/services.md` — services
- `docs/workflows.md` — recipes, checklists, herdr
