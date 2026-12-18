# Fleet access

The managed SSH aliases live in `~/.ssh/config.d/herdr-agents.conf` and ride
`@wgInterface@` to `greennet` (`@wgGreennet@`).

## Tier 0 — Always-On Read-Only Fleet SSH (`agent-ro`, POSIX `bash`)

Use plain hostnames for unattended read-only inspection (authenticates
as `agent-ro` with `/run/secrets/ssh-agent-key`; rack hosts
automatically `ProxyJump` through `agent-jump@@wgGreennet@`):

| Command | Target | Allowed `sudo agent-diag <subcommand>` |
|---|---|---|
| `ssh greennet` | Border router (`@wgGreennet@`) | `network`, `sockets`, `failed`, `nft`, `bgp`, `wg`, `leases`, `incus` |
| `ssh dandelion0` | Rack GPU node (`10.30.0.10`) | `network`, `sockets`, `failed`, `nft`, `smart`, `gpus`, `disks` |
| `ssh hellebore0` | Rack compute node 0 (`10.30.0.20`) | `network`, `sockets`, `failed`, `disks` |
| `ssh hellebore1` | Rack compute node 1 (`10.30.0.21`) | `network`, `sockets`, `failed`, `disks` |
| `ssh hellebore2` | Rack compute node 2 (`10.30.0.22`) | `network`, `sockets`, `failed`, `disks` |
| `ssh nut-office` | Office UPS Pi (`10.62.0.10`) | `network`, `sockets`, `failed`, `ups`, `usb` |
| `ssh nut-rack-2200` | Rack 2200VA UPS Pi (`10.62.0.11`) | `network`, `sockets`, `failed`, `ups`, `usb` |
| `ssh nut-rack-1500` | Rack 1500VA UPS Pi (`10.62.0.12`) | `network`, `sockets`, `failed`, `ups`, `usb` |
@cloudRows@

- `agent-ro`'s login shell is **POSIX `bash`**.
- `agent-ro` is in `systemd-journal`, so `journalctl -u <unit> -n 100 --no-pager`
  and `systemctl status <unit>` work directly without `sudo`.
- `sudo agent-diag <subcommand>` is an immutable Nix-store wrapper and
  the only passwordless `sudo` command available to `agent-ro`.
- KubeVirt VMs with `agent-ro` (nixbot, vm-canary) have no alias: reach
  them through the API server, e.g. `ssh -o ProxyCommand="$(nix build
  --no-link --print-out-paths .#virtctl)/bin/virtctl port-forward -n ci
  --stdio=true vmi/nixbot 22" -o HostKeyAlias=nixbot -i
  /run/secrets/ssh-agent-key agent-ro@nixbot`. On nixbot, `sudo agent-diag
  effects` prints the newest effect runs' logs (`effects <run>`: one
  run's whole log), `builds` the newest build's attribute logs (`builds
  <build>`: that build's), and `logs` lists every log file with its size
  and time (all under its 0700 state directory otherwise).

## Tier 2 — Time-Bounded Elevated SSH (`<host>-ops`, `shamrock` / `wheel`, `nushell`)

- Aliases: `ssh greennet-ops`, `ssh dandelion0-ops`,
  `ssh hellebore0-ops`, `ssh hellebore1-ops`, `ssh hellebore2-ops`,
  `ssh nut-office-ops`, `ssh nut-rack-2200-ops`, `ssh nut-rack-1500-ops`,
  and `ssh <cloud VM>-ops` for each cloud VM above.
- These use short-lived, single-host SSH certificates at
  `~/.ssh/certs/<host>-cert.pub`. They fail with `Permission denied`
  until you hold a grant. **Ask for one yourself:**
  `herdr-grant ssh <host> --ttl 30m --reason "<what and why>"`. It
  prints an `approve at: https://grants.shamrock.systems/r/<id>`
  link; give the operator that link (and what you'll do), and it
  waits up to 30 minutes and installs the certificate once they
  approve. With `--no-wait` it returns at once; `herdr-grant wait
  <id>` collects it later. Ask for the shortest TTL that fits
  (1m..12h; the operator may shorten it), one host per request, and
  say exactly what you'll run. A denied or expired request fails.
  (The operator can also push one from `hawthorn`: `just agent-grant
  <host> [ttl=30m]`.)
- `<host>-ops` logs in as `shamrock` (`wheel`, passwordless `sudo`).
  **Important:** `shamrock`'s login shell is **nushell** (`ls` prints
  a table, not paths; wrap POSIX shell pipelines in `bash -c '...'`).

## GitHub identity

`herdr-gh-token` gets a one-hour installation token for the
`@githubAppSlug@[bot]` GitHub App from OpenBao (logging in with herdr's Keycloak
workload identity; the app's key lives in OpenBao) and caches it. The
repository (`ShamrockSystems/infrastructure`) is public. The app is installed
on it only, with contents, pull requests and issues (write), repository
Webhooks read/write (granted by the operator on 2026-12-17 for failed webhook
delivery recovery) and metadata (read); it cannot touch workflows, checks,
statuses, settings or branch protections, and `gh` commands that need a user
(`gh api user`, `gh auth status` details) do not apply. It is not a ruleset
bypass actor on `main` or `manifests` and cannot approve a PR: `main` takes
merges only through the merge queue, with the operator's approving review
required before a PR can enter it (normal merge commits, no bypass actors on
`main`). The Projects runner, not interactive agents, holds the merge-queue
arming duty with the same app token: after the agent reviewer approves a PR,
the runner enables auto-merge pinned to the reviewed head, so the operator's
approval queues it; agents never merge, enqueue, arm or approve.

The Projects runner on herdr uses that Webhooks permission for failed delivery
recovery: every 5m by default (`PROJECTS_WEBHOOK_RECOVERY_INTERVAL`; on by
default, `PROJECTS_WEBHOOK_RECOVERY=off` disables) it discovers the repository
webhook by its exact payload URL, lists deliveries through `gh`, reports them
to the Projects server, and redelivers those the server schedules. Projects
Postgres owns retry state, backoff and attempt caps, and a redelivery is
recorded with `data.reconciled=true` unless the same GUID was already stored
(that event stays `reconciled=false` and is not duplicated). Merged
`pull_request.closed` is recovered through this redelivery with its original
payload (`merge_sha`, `actor`, `data.reconciled=true`) and closes the ticket;
the worktree sweep no longer closes merged tickets, legacy
`runner-reconciled:<prURL>` synthetic events are historical only, and the
legacy `/v1/runner/tickets/{key}/merged` route is retired. The reconciler
never reads the webhook secret: the runner decodes only hook id, active flag,
events and config URL, never `config.secret`.

## Stacked PRs and `gh stack`

Ordinary PRs target `main` with hard `depends_on` gating. With
`PROJECTS_STACKED_DISPATCH=on` (default off) the orchestrator can opt an
eligible dependency into stacked dispatch via `stack_dependency`; see
`docs/workflows.md` for the opt-in/unstack/rollback runbook and pilot
findings. `gh stack` (v0.3.0) is installed on `herdr` for stack operations.

- **One PR per layer**, linear chain, cap 3 open layers (no forks/fan-in).
  Subtasks keep the parent-bundle/single-PR path.
- **The operator approves every layer:** the `main` ruleset evaluates each
  layer against `main`, so stacking does not reduce required reviews.
- **Agents never merge, enqueue, arm or approve.** Today `CheckConflictFix` and
  arming both refuse stacked PRs (operator enqueues manually). Opt-in stacked
  dispatch is implemented behind `PROJECTS_STACKED_DISPATCH`; stack-aware
  review/arming/queue handling (INFRA-144: arm only the top PR with
  `includeStack:true` after every layer is agent-review-approved) is planned,
  not implemented yet.
- **Linking is runner/operator-owned** via `gh stack link` (PR URLs/numbers
  only) with REST `POST /stacks` as runner fallback. Workers do not unilaterally
  link, restack or unstack PRs. Projects detach (`stack_dependency`
  `stacked:false`) restores hard blocking without touching GitHub; use
  `gh stack unstack <N>` there when a GitHub stack must be removed.
- **Conflicts are manual (`conflicts_manual`):** never auto-fix or
  cascade-rebase a stacked PR. Dequeue first (`GH006` blocks pushing to a
  queued branch), then use GitHub's server-side **Rebase stack** *or* local
  `gh stack rebase` + `gh stack push` — do **not** run `gh stack sync` after a
  server-side Rebase stack (it re-rewrites all layer heads and re-runs CI).
- **Fail closed when unsure:** if stack membership, base branch, queue state or
  conflict scope is unclear, abort, push nothing, and escalate to the operator
  (a deleted `origin/agent/<lower>` fails the worktree setup; never fall back
  to `main` silently).
