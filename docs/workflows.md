# Workflows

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
| Kubernetes day-2 apps (Argo CD) | add the app aspect to the cluster's aspect and open a PR; once merged, CI renders it into the protected `manifests` branch that Argo CD syncs (Argo reads the public repository with its retained read-only SSH deploy key, `git@github.com:ShamrockSystems/infrastructure.git`). By hand: `just k8s render [cluster]` (`--dry-run` to see the diff; a real render first pushes the environment's Nix images to the cluster's cache) |
| Push day-2 Nix images to the cluster's cache | `just k8s cache-push [cluster]` |
| CI (nixbot) | open a same-repo PR: nixbot posts a check run per `checks` attribute automatically; PRs from forks are ignored (no eval, build, checks or effects). Run the same set locally with `nix flake check`, or one with `nix build .#checks.x86_64-linux.<name>` |
| Merge a PR | the operator reviews and approves; merges to `main` go only through the merge queue, as normal merge commits, with the operator's approval required before enqueue and no bypass actors (`main` and `manifests` are GitHub rulesets applied by the operator, not this repo) |
| Agent PRs and the merge queue | the agent opens a PR and the agent reviewer approves it (its verdict, not a GitHub approval); the operator approves and enqueues the PR, and the merge queue merges it once required checks pass. Any push creates a new head, so the delta review and the operator's approval are needed again. A PR ejected from the queue gets the `queue-failed` label and the reason (with failing queue checks) in its ticket thread, nixbot posts failed queue builds to #nixbot, and the orchestrator dispatches a fix-up or leaves it for the operator |
| Size and shape of a change | `nix run .#pr-metrics -- [base] [head]` (default `origin/main`, `HEAD`): size by area, whitespace churn, comment share, Go test ratio and complexity growth, rework, docs growth, new knobs and migrations, with advisory flags; agent reviewers run it |
| Inspect generated configs | `nix build .#arista-startup-config`, `nix build .#easysmart-config`, `nix build .#tofu-cloudflare.config`, `nix eval .#ipam...` |

## CI, PRs and merging

The repository is public. `main` and `manifests` are enforced protected
branches (GitHub rulesets applied by the operator, not in this repo).
Merges to `main` go only through the merge queue: an approving review from
the operator is required before a PR can enter the queue, the queue builds
`gh-readonly-queue/main/*` with nixbot, and entries land as normal merge
commits. The `main` ruleset has no bypass actors; the `manifests` ruleset
allows nixbot's `shamrock-ci` app and the operator's by-hand `just k8s
render`. The `shamrock-agents` app is not a bypass actor on either ruleset,
cannot edit protections and cannot approve PRs.

nixbot builds same-repository PRs automatically (including agent branches
and merge-queue groups) and ignores pull requests from forks: no eval,
build, check run or effect. Argo CD reads the public repository with the
read-only SSH deploy key kept from when it was private.

Projects tracks main's CI state from the repository webhook alone
(INFRA-134; no GitHub API call, no Checks permission): push, check_run and
check_suite events of the Shamrock CI app (`keys.shamrockCiGithubAppId`)
on main, its merge-queue branches or a sha pushed to main. Main's head is
the merge-queue commit, so its eval/build finish on the queue branch before
the push and only effects run after it. The state is `running`, `green`,
`failing`, `effects_failing`, `stuck` or `unknown` (until the first push
after a deploy); a failure counts after 10 minutes, and stuck means no
check 15 minutes after the push, eval/build unfinished after 30 minutes, or
effects unfinished an hour after the build went green. Each change emits
one `ci.main.changed` event with stable `ci:<owner/repo>:<branch>:<kind>:<name>`
fingerprints; the thresholds and their rationale are in the header of
`modules/kubernetes/apps/projects.nix`.

An actionable canonical transition (into `failing`, `effects_failing`, `stuck`,
or into `green` ending a red episode, `red_ended` on the event; a healthy
push settling `running -> green` does not) wakes a reactive orchestrator pass
through a `ci.main.changed` trigger; raw check and push events never trigger
passes. The trigger starts at the current event tail when installed, and the
agenda renders a compact line (`main: green -> failing at <sha7>, 3 uncovered`)
without event free text. The brief carries a read-only `ci` section with the
branch state, why, head age, red/stuck/last-green/last-finished SHAs and only
confirmed actionable items (a provisional failure shows only as `why`), each
with `covered_by` from the open or recent-wontfix `ci-main` ticket covering its
fingerprint; no check output enters it, and with no push yet it reports
`unknown` with `unknown_reason` (no backfill). Tickets labelled `ci-main` show a
read-only derived `ci` section in `get_ticket` (branch state, why, head SHA,
red/stuck/last-green SHAs, unknown reason, and each `CI-Fingerprint:` line's
status: `failing`, `covered` or `cleared`, current head SHA and age), while the
ticket body keeps the static evidence. On those canonical transitions the
server posts minimal state notes to the threads of open `ci-main` tickets (a
new failure joining the set, `main green at <sha7>; please close` when cleared,
`stuck`, and `effects_failing` noting a possible grants failure), tied to the
state-change event so duplicate deliveries and ticks do not repeat them; the
notes are internal system messages and do not wake another pass.

The events pipeline's own health is surfaced alongside the state (INFRA-137):
`brief.ci` shows
`last_event_at` and `last_event_age_min`, and sets `stale` plus a
`stale_warning` when no GitHub CI webhook event (push, check_run or
check_suite) has been recorded for the project within
`PROJECTS_CI_EVENT_STALE_AFTER` (default 24h), so a silent feed cannot look
like a quiet green main. Nothing is backfilled from the event log: the state
still starts `unknown` until the first main push.

Each orchestrator pass then acts on that `ci` section, never deriving CI
itself (step "CI on main" in `DefaultOrchestratorPrompt`, INFRA-138). For
uncovered confirmed items it files at most one `ci-main` ticket per pass
(triage, urgent, one `CI-Fingerprint:` line per item, head SHA, check names,
conclusions, `details_url`, first-bad/last-green SHAs, best-effort culprit and a
repro command) and posts one line on the culprit ticket; covered items get no
new ticket. It pages the operator once per new episode for `stuck` and
`effects_failing` (an effect failure may be a denied or expired grants
approval), never for eval/build failures, and reports `unknown` only as a
summary line. It does not repeat the server's thread notes, adding a
`main green at <sha7>; please close` note only where one is missing; it never
closes tickets. Eval/build tickets may be triaged to ready and dispatched as
PR-only fixes at `tier_min 3` (a revert of the culprit is fine; deleting,
skipping or weakening checks, or editing `nixbot.toml` or `modules/ci/`, needs
the operator's OK); effect and stuck tickets are never dispatched. The pass
summary carries a `CI main:` line (state, uncovered/covered counts, unknown
reason). A project that sets its own `orchestrator_prompt` gets none of this
until the operator updates that override.

### PR builds

nixbot builds a same-repository PR when GitHub sends `opened`,
`synchronize`, `reopened`, or `edited` with a base-ref change (a retarget).
It does **not** build open PRs when `main` advances: GitHub emits no event
for a base advance, so green check runs on the PR head SHA stay valid
against the old base; a push to `main` builds only `main` (and reuses the
just-merged PR's build by tree hash). GitHub **Re-run** and `nbo build
restart` re-run the build's recorded commit/eval. The merge queue builds
the merged tree before it lands, so that build is the gate; to check a PR
against the latest `main` early, rebase it.

## Checklists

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

## herdr's own environment is in this repo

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

## Deploying hosts from `herdr`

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

## Hazards

- **Restarting herdr ends every agent and terminal inside it**
  (`virtctl restart herdr`, a reinstall, a node reboot that can't
  live-migrate it). A drain live-migrates it instead.
