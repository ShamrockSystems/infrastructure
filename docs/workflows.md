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
| Agent PRs and the merge queue | the agent opens a PR and the agent reviewer approves it (its verdict, not a GitHub approval); the Projects runner arms auto-merge pinned to the reviewed head; the operator approves in batches, and each approval queues the PR for the merge queue, which merges it once required checks pass. Any push creates a new head, so the delta review and the operator's approval are needed again. The operator can also enqueue a PR by hand. A PR ejected from the queue gets the `queue-failed` label and the reason (with failing queue checks) in its ticket thread, nixbot posts failed queue builds to #nixbot, and the orchestrator dispatches a fix-up or leaves it for the operator |
| Stacked PRs in Projects (opt-in, flag off) | Projects records every ticket PR's GitHub stack layer (probe + webhooks), shows stack groups with positions, `needs_stack_rebase` and `stack_conflict` in the brief/`get_board`/`get_ticket`/`GET /api/v1/projects/<slug>/stacks`, and — with `PROJECTS_STACKED_DISPATCH=on` — lets the orchestrator opt an eligible hard dependency into stacking (`stack_dependency`, linear chain cap 3). The runner links the PRs (`gh stack link`, REST fallback); workers branch from `origin/agent/<lower>`. See [Stacked PRs](#stacked-prs) for the rules and runbook. It never rebases, arms or conflict-fixes a stack: every stacked PR, the bottom layer included, is refused by the conflict-fix and arming guardrails, so the operator rebases (Rebase stack or `gh stack rebase`) and enqueues stacks by hand. Each layer is its own queue entry and gets its own dequeue/merged-close webhook, so `queue-failed` and the ticket close land on every affected ticket; a stacked layer's queue note names the stack and the failing checks of the other layers (INFRA-142) |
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
or into `green` from a non-green state) wakes a reactive orchestrator pass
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
on every webhook recovery scan the herdr runner re-reads the repository
webhook's active flag and event names (never its secret, payloads or
headers) and reports them. If the hook lacks any of `push`, `check_run` or
`check_suite`, the server logs the transition, records the missing names in
`ci_status.unknown_reason` (the reducer preserves them across push/check
events and ticks), and posts one project note per unhealthy episode (the
marker resets when the hook is healthy again). `brief.ci` also shows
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

### PR builds and base refresh

nixbot builds a same-repository PR when GitHub sends `opened`,
`synchronize`, `reopened`, or `edited` with a base-ref change (a retarget).
It does **not** build open PRs when `main` advances: GitHub emits no event
for a base advance, so green check runs on the PR head SHA stay valid
against the old base; a push to `main` builds only `main` (and reuses the
just-merged PR's build by tree hash). GitHub **Re-run** and `nbo build
restart` re-run the build's recorded commit/eval and are **not** a base
refresh.

The opt-in `[base_refresh]` settings in the default branch's `nixbot.toml`
(default off; `modules/hosts/nixbot/nixbot-base-refresh.patch`) add
coalesced refreshes through nixbot's normal PR merge/eval/build/cancel
pipeline, with `prApproval` still off, `effects_on_pull_requests = false`
and no new secret:

- **Automatic near-merge refresh:** when `enabled = true` in `mode = "near"`
  or `"all"`, only a green non-PR `main` build (never a failed main, PR,
  tag or `gh-readonly-queue/*` build) schedules one scan per repo/base. The
  scan is debounced `quiet_seconds = 90` after the latest green main build
  and capped at `max_delay_seconds = 600` from the first pending request
  while main keeps moving. It skips closed/merged/draft/fork PRs,
  non-default targets, merge conflicts, PRs whose current merge tree
  already has a reusable build, and PRs whose failed head+base+tree
  fingerprint matches; the latest base is fetched when a refresh starts.
  `mode = "near"` (default when enabled) refreshes only near-merge PRs:
  open non-draft PRs carrying the GitHub label `ci:ready` (`label` is
  configurable; empty disables that signal) and/or an approving trusted
  review from an owner/member/collaborator (`approving_review = true`).
  `mode = "all"` also trickles the other eligible open PRs after
  near-merge ones; `mode = "off"` is on-demand only.
- **Debounce, cap, priority and one-active policy:** one pending intent per
  PR (keyed project+PR, no base SHA, persisted in Postgres across
  restarts), ordered near-merge first and then oldest pending request
  first; at most one refresh build active per project, pausing while a
  non-refresh main build or a deploy/render (kind `push`) effect is pending
  or running. A PR push/retarget/close supersedes its pending intent and
  active refresh; a main move cancels an active refresh for the old base
  and leaves one follow-up for the newest base. A failed refresh records
  its fingerprint and is not auto-retried for the same head+base+tree
  until the tree changes or someone requests it.
- **On-demand `/refresh`:** with `[base_refresh] enabled = true` in any
  mode (including `off`), an authorized actor (repo
  writer/owner/member/collaborator, the PR author, or a nixbot
  admin/operator) can request a refresh with a signed GitHub `/refresh` PR
  comment (the existing `issue_comment` webhook; not delivered to event
  effects) or `POST
  /api/repos/github/ShamrockSystems/infrastructure/pulls/<n>/refresh`
  (shape `POST /api/repos/<forge>/<owner>/<name>/pulls/<n>/refresh`). It
  coalesces into the same one-per-PR queue, bypasses automatic mode filters
  and the failed-fingerprint cache, rejects unauthorized and fork PRs, and
  records a skip reason when disabled, closed, draft, conflicting or
  already current. `GET /api/repos/<forge>/<owner>/<name>/refreshes` and the
  repo and build pages show pending/active/skipped/failed state and
  reasons.

**Projects integration:** reactive Projects passes wake on `github.push` for
`refs/heads/main` (queue, tag and other-branch pushes are filtered out) and
on `ticket.updated` adding `review-approved` or `changes-requested`; review
verdict wakes require internal/operator trust. On `review-approved` (or an
approving trusted review) the orchestrator adds `ci:ready` to the ticket's
open non-draft PR with `gh pr edit` as `shamrock-agents`, and removes it on
`changes-requested`. On a main move the orchestrator relies on nixbot's
automatic near-merge refresh instead of fanning out; it posts a targeted
`/refresh` PR comment only for a specific ticket PR that is not marked,
whose last refresh failed, or when a refresh was explicitly requested. The
REST endpoint is for the operator, UI and automation, not an orchestrator
HTTP call. The orchestrator never approves, merges, enqueues, arms,
force-pushes or touches another ticket's PR.

**Rollout:** after the patch is deployed on nixbot, enable
`[base_refresh] enabled = true` on `main`'s `nixbot.toml` (nixbot reads
only the default branch's copy, so a PR cannot enable it for itself). Start
in `mode = "off"` and request `/refresh` on one PR, watching the repo build
page or refresh API until its fresh check runs against the latest `main`
are green; then switch to `mode = "near"` so approved PRs marked `ci:ready`
refresh automatically after green main builds; only optionally switch to
`mode = "all"` to trickle all eligible open PRs. The patch header
(`modules/hosts/nixbot/nixbot-base-refresh.patch`) records the upstream
follow-up (https://github.com/Mic92/nixbot/issues/328) and when to drop the
patch; re-check it when the nixbot input is next bumped.

### Stacked PRs

**Status (INFRA-152, 2026-12-18):** ordinary one-PR-per-ticket branches
against `main` and hard `depends_on` gating remain the default. Opt-in
stacked dependency dispatch (INFRA-143 sub-tickets 1–5) is implemented but
dormant until `PROJECTS_STACKED_DISPATCH=on` is set deliberately after merge
and deploy; stack-aware review, arming and queue handling (**INFRA-144**)
remains an approved direction, **not yet implemented**. The conflict/ops
policy below is enforced today (`CheckConflictFix` refuses stacked PRs as
`conflicts_manual`, `store/arm.go` refuses non-`main` bases, and `gh stack`
v0.3.0 is installed on `herdr`).

**Rules (every surface):**

- **One PR per layer** in a linear chain, cap 3 open layers (`MaxStackChainLength`;
  no forks or fan-in). Subtasks stay on the existing parent-bundle / single-PR
  path.
- **The operator approves every layer:** the `main` ruleset evaluates each
  layer against `main` (required reviews, `nixbot/nix-eval`,
  `nixbot/nix-build`), so stacking never reduces operator approvals.
- **Agents never merge, enqueue, arm or approve.** Until INFRA-144 lands,
  arming refuses stacked PRs and the operator enqueues stacks manually. The
  approved direction for INFRA-144 is to arm only the top PR with
  `enablePullRequestAutoMerge(includeStack:true)` once every layer is
  agent-review-approved (never a bottom PR alone).
- **Orchestrator discretion (how and why):** with `PROJECTS_STACKED_DISPATCH=on`,
  stacking is chosen at the orchestrator's discretion for explicit hard
  dependencies whose blocker has an open non-draft PR on `agent/<key>` and
  the brief marks the item `stack_eligible` — weigh unblocking dependent work
  earlier against cascade-rebase/CI churn and the same *N* operator approvals.
- **Stack linking is runner/operator-owned** via `gh stack link` on `herdr`
  (PR URLs/numbers only, never branch names or `--open`) with REST
  `POST /repos/{owner}/{repo}/stacks` fallback. Workers do not unilaterally
  link, restack or unstack PRs.
- **Conflicts are manual (`conflicts_manual`):** `CheckConflictFix` refuses
  any PR whose base is not the project's base branch. Agents never improvise
  a cascade rebase.
- **Fail closed when unsure:** if stack membership, base branch, queue state
  or conflict scope is unclear, stop, abort any rebase, push nothing and
  escalate to the operator.

**Opt-in stacked dispatch (INFRA-143 runbook):**

- **Enable and roll back:** `PROJECTS_STACKED_DISPATCH` (server env, default
  `off`; `modules/kubernetes/apps/projects.nix` leaves it unset) gates
  `stack_dependency(..., stacked: true)` and the runner's stack-link targets.
  Detaching (`stacked: false`) always works, even with the flag off.
  `dispatch_conflict_fix` and arming stay refused for stacked PRs. Flip the
  flag `off` to stop new opt-ins and runner linking immediately; migration
  034/035 and read-only stack awareness stay intact.
- **Choose and opt in:** the brief annotates `stack_eligible: true` on a
  `dependency_blocked` item with one unfinished blocker whose stored state is
  stackable now: same project with `repo_url`, blocker `in_review` without
  `changes-requested`, probed open non-draft non-conflicting
  `app/shamrock-agents` PR on `agent/<lower>`, no fork or other stacked edge,
  trusted (`swarm-eligible` if foreign), dependent has no open PR on the base
  branch, and the open chain after adding it has at most 3 layers. The
  orchestrator calls the MCP tool `stack_dependency {ticket_key, blocker_key,
  stacked: bool}` (same `ValidateEditTicket` auth as `add_dependency`; the
  hard `depends_on` edge must already exist). Stack a tight linear dependency
  when the dependent can build cleanly on the blocker's stable open PR and
  waiting for merge would stall throughput; do not stack independent work, an
  unstable/conflicting/draft blocker PR, a chain already at 3, or subtasks
  (parent bundle or single PR). Stacking never reduces approvals: every layer
  still needs its own operator approval and full nixbot eval/build.
  `stacked: false` clears the stored stack columns, restores hard
  `depends_on` blocking immediately, and does not touch GitHub (the thread
  note says Projects never calls `gh stack unstack` automatically).
- **Satisfied flow and workspace:** a satisfied stacked edge leaves
  `dependency_blocked` and the dependent appears in its normal brief list
  (`ready`, `changes_requested`, `stale_reviews`, …) with compact `stacked_on`
  `{key, pr_number, base_ref, link_status, needs_stack_rebase}`. A new run
  snapshots `base_branch` (`stack_base_ref`, or the dependent PR's actual
  `base_ref` after a retarget); `workspace.Prepare` branches a new worktree
  from `origin/agent/<lower>` and fails loudly when that branch is missing
  (no silent fallback to `origin/main`), while fix-up runs reuse the existing
  worktree untouched. The worker prompt tells it to run `gh pr create --base
  agent/<lower> --head agent/<upper>`, never push the lower/trunk branch and
  never run `gh stack` link/merge/submit/push/sync or `gh pr merge`.
- **Runner linking:** `POST /v1/runner/stacks/link-targets` returns pending
  stacked edges (empty while the flag is off); the runner re-checks live
  GitHub state (open, non-draft, same repo, `app/shamrock-agents`,
  `U.baseRefName == B.headRefName`, open chain ≤ 3) and runs `gh stack link
  <stack-number-or-B-url> <U-url>` with PR URLs/numbers only — never branch
  names (they auto-push) or `--open` — from the ticket worktree or project
  bare repo with an origin remote. If `gh stack` is missing or fails with a
  non-validation error, the fallback is REST `POST /repos/{owner}/{repo}/stacks`
  (or `/stacks/{n}/add`) via `gh api -X POST -H "X-GitHub-Api-Version:
  2026-03-10"`. Transient errors ("Another stack operation is in progress",
  409/5xx, network) are retried; `POST /v1/runner/stacks/linked` records
  `linked` with stack number and method (`gh-stack` or `rest`), or counts
  failed attempts and after 3 marks `failed` and posts one thread note. The
  runner allowlist never merges, submits, pushes, syncs, unstacks, approves
  or arms; the `pull_request.stacked` webhook/probe refresh stack rows.
- **Lower-PR changes:** a push to a lower branch does not update upper
  layers; INFRA-142's `needs_stack_rebase` flags the drift, and
  `stack_conflict` flags conflicts (handled manually). Do not stack another
  layer on top when either is set: pause/note it for the operator. Rebase
  with server-side **Rebase stack** or local `gh stack rebase` + `gh stack
  push` (never `gh stack sync` after a server-side Rebase stack). A blocker
  `changes_requested`, moving out of `in_review`, PR replacement/close/draft,
  or retarget away from the base branch makes the edge unsatisfied and
  re-blocks new dispatches and forward transitions (in-flight runs continue;
  the thread note names the blocker and old/new PR).
- **Unstack and branch recovery:** per-edge detach is
  `stack_dependency(..., stacked: false)`; GitHub unstacking is
  `gh stack unstack <N>` (or the GitHub UI **Unstack** / Stacks REST API;
  merged or queued PRs cannot be unstacked). Unstacking keeps each open PR's
  current base branch, so retarget upper PRs to `main` (or rebase/merge
  sequentially) when returning to ordinary one-PR-per-ticket flow.
  - **Missing `origin/agent/<lower>` before a new worktree:** `workspace.Prepare`
    fails loudly with an actionable error (no fallback to `origin/main`);
    detach with `stack_dependency(..., stacked: false)` or rebase/retarget the
    dependent PR to `main` by hand.
  - **Blocker merges (`done`):** the edge resolves, GitHub auto-retargets and
    auto-rebases remaining upper PRs onto `main` and deletes the lower
    branch; a dependent with no PR yet bases its next run on `main` (not the
    deleted branch), and delta review follows the retargeted head.
  - **Blocker closed `wontfix`:** the edge detaches (`stacked = false`);
    GitHub does not auto-rebase, so `origin/agent/<lower>` may be unmerged or
    stale — rebase the dependent onto `main` before opening/merging its PR.
  - **Blocker `changes_requested`, moved out of `in_review`, PR replaced,
    closed, draft, or base retargeted:** the edge is invalidated and the
    dependent re-blocks with a thread note; re-stack with `stack_dependency`
    once the blocker PR is valid again, or unstack. A dependent PR retargeted
    to `main` (partial merge or manual unstack) makes the next run use the
    PR's stored `base_ref` (`main`), never the stale `stack_base_ref`.

**INFRA-141 pilot findings (verified on this repo's ruleset):**

- `gh stack` v0.3.0 works on `herdr` worktrees (`init`/`add`/`submit`/`link`/
  `rebase`/`push`/`sync`, conflict continue/abort; `push`/`sync` use
  `--force-with-lease`). `gh stack link <PRs>` links on GitHub without
  populating local tracking.
- `enablePullRequestAutoMerge(includeStack:true)` works as `shamrock-agents`
  (API version `2026-03-10`). Arming the top covers all downstack layers;
  arming the bottom covers only the bottom. `expectedHeadOid` is a
  mutation-time guard only, and auto-merge persists across stack rebases
  (so INFRA-144 must track its own diff/head identity).
- A `main` move does **not** auto-rebase a stack. GitHub's server-side
  **Rebase stack** rewrites all layer heads, updates the bottom base to new
  `main`, retains approvals (`dismiss_stale_reviews_on_push=false`; review
  commit SHAs remain old), and re-runs CI on every layer.
- Running local `gh stack sync` after a server-side **Rebase stack** does
  **not** fast-forward: it re-rebases and force-pushes different SHAs,
  causing a second full CI rerun.
- Pushing to a lower branch re-runs only lower CI and does **not** update
  upper layers.
- A partial merge (bottom PR alone) auto-retargets and auto-rebases/
  force-pushes the remaining upper PRs onto `main` and deletes the merged
  branch (`delete_branch_on_merge=true`).
- Pushing to a queued branch is rejected with `GH006` until dequeued.
- Merge queue (`max_entries_to_merge=16`, `max_entries_to_build=1`): a 3-PR
  stack enters as 3 `MergeQueueEntry` rows, builds sequentially on the prior
  queue head (`gh-readonly-queue/main/pr-<N>-<baseSHA>`), and merges
  atomically. Closing/removing a middle layer removes upper layers from the
  queue while lower layers keep merging.
- **Not yet verified (explicit follow-ups):** REST
  `PUT /pulls/{n}/merge-async` success path (pilot used UI "Enqueue stack"),
  stacks larger than the ~24-entry queue buffer, actual failed-check
  ejection, and `queue-failed` labeling on mapped Projects tickets.

**Operator runbook — rebasing or resolving a conflicted stack:**

1. **Check queue state first:** if any PR in the stack is in the merge
   queue, remove/dequeue it before pushing (`GH006` blocks pushes to queued
   branches).
2. **Pick *one* rebase path (never combine blindly):**
   - **Preferred for clean rebases / `main` moves — server-side:** click
     **Rebase stack** in the GitHub merge box. All layer heads rewrite,
     approvals persist (`dismiss_stale_reviews_on_push=false`), and CI
     re-runs on every layer. Afterwards, **do not** run `gh stack sync` from
     a worktree (that re-rebases and force-pushes again); fetch and reset
     local branches to `origin/*` instead.
   - **When conflicts need resolution — local `gh stack`:** in a clean
     worktree tracking the stack, `git fetch origin`, run
     `gh stack rebase` to walk each layer, resolve conflicts keeping both
     sides' intent (never merge `secrets/` or `.sops.yaml` blindly; abort
     with `gh stack rebase --abort` if unsure), verify touched checks and
     `git range-diff` per layer, then run `gh stack push` (uses
     `--force-with-lease`).
3. **Wait for green CI** (`nixbot/nix-eval` + `nixbot/nix-build`) on every
   layer. Note that pushing to a lower layer alone does not update upper
   layers. Re-approve any layer whose diff changed.

**Rollout and rollback:**

- **Rollout order:** A (INFRA-141 pilot, done) → B (INFRA-142 read-only
  stack awareness, done) → C (INFRA-143 opt-in stacked dispatch, sub-tickets
  1–5 done; dormant until `PROJECTS_STACKED_DISPATCH=on` is set after merge
  and deploy) → D (INFRA-144 stack-aware review/arming/queue, pending) → E
  (INFRA-145 policy/docs, merged). `shamrock.kubernetes.projects.armAutoMerge`
  stays dormant (`false`) until explicitly enabled after INFRA-144.
- **Rollback:** detach edges with `stack_dependency(..., stacked: false)`
  (restores hard `depends_on`, never touches GitHub) and set
  `PROJECTS_STACKED_DISPATCH=off` to stop new opt-ins and runner linking.
  On GitHub, unstack open PRs with `gh stack unstack <N>` (or the UI
  **Unstack** / Stacks REST API; merged or queued PRs cannot be unstacked).
  Because unstacking keeps each PR's current base branch, retarget upper PRs
  to `main` (or rebase/merge sequentially) when reverting to ordinary
  `depends_on` gating. Disable `armAutoMerge` if enabled.

**Follow-up design (not in INFRA-145) — automated cascade-aware conflict
fixes:** if automated conflict resolution for stacked PRs is wanted later,
implement it as a separate tested ticket covering:

- worktree and `gh stack` chain tracking (refusing to run `gh stack sync`
  after a server-side Rebase stack);
- per-branch exact `--force-with-lease=<branch>:$OLD` leases across every
  layer (aborting if any branch moved or is queued/`GH006`);
- stack-scoped attempt limits and head/base tracking (not just per-PR);
- off-limits (`secrets/`, `.sops.yaml`) and file-count checks across the
  whole stack, plus per-layer `git range-diff` verification;
- coordinated abort (`git rebase --abort` / push nothing) if any layer
  fails.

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
