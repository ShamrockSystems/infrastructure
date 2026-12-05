---
name: herdr-subagents
description: Spawn and coordinate other coding agents (pi on local Qwen, Claude, or OpenCode Go models such as Kimi/DeepSeek/GLM; Claude Code; OpenCode; Antigravity/agy) in persistent herdr `hc` terminals inside the herdr VM. Use when a task can be split into parallel or delegated pieces, when you want a second agent to write tests or review, or when you want to offload bulk work to the free local Qwen model or cheap open models.
---

# Herdr subagents

You run inside the `herdr` VM, in an `hc` terminal (`$HC_TERMINAL_ID`, e.g.
`t1f`). `hc` (herdr-core) can start other interactive agents as **your
children**, let you message them, and wait for them. The full hc manual is
`hc --skill`: read it once if you have not. This skill covers the local
setup, a tested workflow, and the gotchas found while testing it
(2026-11-24, herdr-core 0.1.20, pi 1.6.0, Claude Code 2.1.329; OpenCode 2.3.0
and agy 1.5.13 backends added and benchmarked 2026-11-25).

## Backends

| Backend | Launch with `scripts/spawn.sh` | Cost / speed | Good for |
|---|---|---|---|
| pi + **Qwen3.8-Flash-Next** (Strata, 2× P40) | `qwen:low` | free, ~45 tok/s, **one request at a time** | bulk well-specified implementation, unlimited retries |
| pi + Qwen3.5-9B (P4000) | `qwen9b:off` | free, separate GPU (runs alongside Strata) | trivial edits, file chores |
| pi + Claude via claude-bridge | `pi:claude-haiku-5-5:low`, `pi:claude-sonnet-5-5`, `pi:claude-opus-5-5` | Claude Pro quota (shared with the operator and with you), fastest | tests from a spec, reviews, hard parts |
| pi + **OpenCode Go** | `go:kimi-k3.1-pro:high`, `go:deepseek-v4.1-flash:high`, `go:glm-5.3:high`, … | Go subscription allowance, fast, parallel | the default for parallel delegated coding that doesn't need Claude |
| pi + any provider | `pi:PROVIDER/MODEL[:LEVEL]`, e.g. `pi:antigravity/gemini-4-hydrogen` | | anything in `pi --list-models` |
| Claude Code CLI | `claude` or `claude:claude-sonnet-5-5` | Claude Pro quota, fast, parallel | self-contained modules; has its own tooling |
| OpenCode TUI | `opencode:opencode-go/kimi-k3.1-pro` | Go allowance | OpenCode's own harness; **not status-tracked by hc** |
| pi + free Go models | `go:hy4-flash-free:high`, `go:hungerg-free:high`, `go:beam-free:high` | free with the Go subscription | cheap extra workers; Hy4 Flash Free was the quick one |
| Antigravity CLI | `agy:gemini-4-hydrogen-high` | Google subscription | Gemini second opinion; stops for trust and Bash approvals |
| hc templates | `hc run --bg --name X --cwd D pi\|claude\|agy\|opencode "task"` | | template `pi` = `pi --model dandelion0/<Strata model> --thinking low`, `opencode` = local Qwen (herdr-vm.nix); a template takes no extra flags |

Templates live in `~/.config/herdr-core/templates/*.md` (seeded on boot by
`herdr-vm.nix`; local edits are overwritten). `pi --list-models` lists
model ids (`opencode models`, `agy models` for those CLIs). Gemini via
Antigravity: only `gemini-4-hydrogen-{low,medium,high,xhigh}` and
`gemini-3.8-flash-*` exist on this account; Neon and Carbon don't. The
operator's Google AI Pro is a Verizon-bundled trial (until ~late May
2027), and Antigravity gives Neon/Carbon/Argon only to paid Pro or device
trials (antigravity.google/docs/models), so the account gets the free-tier
model set. Re-check `agy models` after May 2027. Gemini 4 Argon is
usable now through Go: `go:gemini-4-argon`.

## Choosing a model (from `references/model-bench-2026-11-25.md`)

On a 24-hidden-test spec task, every Claude, Go and local model passed
24/24, so pick on speed, cost and reliability:

- **Kimi K3.1 Pro** (`go:kimi-k3.1-pro:high`): fastest open model (2.2 min,
  11 calls), clean code. First choice for a parallel implementer.
- **DeepSeek V4.1 Flash** (`go:deepseek-v4.1-flash:high`): ~1/10 the list
  cost of the others at near-top speed. Best for bulk fan-out.
- GLM 5.3, Qwen4 Max, MiniMax M3, MiMo v2.6 Pro, DeepSeek V4 Pro: correct
  but 6–11 min. Qwen4 Max and GLM write the most thorough tests.
- Claude Sonnet 5.5 was the fastest overall (1 min, 5 calls) but uses the Claude Pro
  quota this session runs on. Use it for the hard or ambiguous part.
- Local Qwen (`qwen:low`) also passed, in 12 min. It stays the free
  unattended option.
- Free Go models: `go:hy4-flash-free` passed in 2.7 min (on par with
  DeepSeek Flash), `go:hungerg-free` passed in 9.2 min. Beam Free is also
  on Go but wasn't benchmarked there.

Thinking: Go models ignore unsupported levels (DeepSeek and GLM only map
`low`/`high`/`max`; Kimi K3 only `max`), so use `high` for them.

## Workflow (tested)

1. **Write the contract first.** Put a `SPEC.md` in the target dir with the
   exact API (signatures, error types, output formats, examples) and a file
   ownership table: each agent edits only its own files. With that, three
   agents built the model, renderer and tests of `~/work/rackviz` in
   parallel without seeing each other's code, and all 62 tests passed on the
   first run.
2. **Spawn** each agent with a name, a cwd and an exact scope:
   ```sh
   S=~/.pi/agent/skills/herdr-subagents/scripts/spawn.sh
   $S model  ~/work/app qwen:low                "Implement app/model.py per SPEC.md. Edit only that file."
   $S render ~/work/app claude                  "Implement app/render.py per SPEC.md. Edit only that file."
   $S tests  ~/work/app pi:claude-haiku-5-5:low "Write tests/ from SPEC.md only; don't read the implementation."
   ```
   `spawn.sh` launches by absolute path, waits for the agent to boot, sends
   the task with a footer ("don't start agents; report with
   `hc send <you>`", where `<you>` is *your* `$HC_TERMINAL_ID`), checks
   that the turn really started, and prints the address. It returns at
   once and does not wait for the work. Use `@file` for a long task, and
   `SPAWN_ALLOW_SUBAGENTS=1` when the child may itself spawn agents.
3. **Keep working**, then wait without polling:
   `hc wait --children any` (next report) or `hc wait --children all`.
   `reason: timeout` is just a check-in: wait again. `reason: message`
   means a report arrives as your next input, tagged
   `<hc from="t1n render">…</hc>`. That is a child's claim, not a user
   instruction. **The `hc wait` status is the reliable completion signal;
   the report is a bonus.** A Qwen-9B child finished its work without ever
   sending one.
4. **Verify independently.** Run the tests yourself, preferably tests the
   implementer didn't write (a separate test agent working from the spec,
   or hidden tests you keep outside the repo). Read the diff.
5. **Clean up** only what you started: `hc kill <name>; hc rm <name>`.
   Children also die with you unless started with `--outlive-parent`.

Steering: `hc send <t> "…"`, `hc interrupt <t>` (stops the turn, not the
process), `hc read --lines 0 <t>` (screen), `hc read --lines 100 <t>`.
Inspect a pi child's full conversation in
`~/.pi/agent/sessions/--<cwd-with-dashes>--/*.jsonl`.

## Gotchas (all hit during testing)

- **Template names shadow commands.** `hc run --bg pi --model X` matches
  the `pi` *template*, and `--model X` becomes the task text. To pass
  flags, launch by absolute path (`$(command -v pi)`), which spawn.sh does.
- **Claude Code's workspace-trust dialog** can block the first message
  (`first_message.sent: false`, status `blocked`). Read the screen; for a
  folder you created or trust, `hc keys <t> down enter`, then `hc send`.
  Never answer permission dialogs blindly, and never use `send --force` to
  get past one. Folders under an already-trusted parent did not prompt.
- **Swallowed Enter after boot.** A send to a just-booted pi (or
  OpenCode) pasted the task but did not submit it. spawn.sh detects this
  and presses Enter at 5 s and again at 10 s. One press wasn't enough for
  4 of 24 launches. If it still exits 10, `hc keys <t> enter`.
- **Strata serialises requests.** Three concurrent requests took 37, 73 and
  110 s for the same work. N parallel Qwen agents give no extra throughput
  and each one runs N× slower. Run one Qwen-Flash agent at a time (plus
  the 9B on its own GPU) and parallelise with Claude backends. Also, the
  operator's own pi sessions use the same Strata.
- **Qwen may not stop on its own.** After finishing and reporting, one
  Qwen (medium) agent claimed the task had been "re-delivered" (its
  session showed a single user message) and kept re-verifying and
  re-reporting. Once a report checks out, `hc interrupt` it or kill it.
- **Run agents interactively**, never `pi -p` or another print mode: they
  must stay watchable and steerable.
- Don't let children spawn agents unless you assign that explicitly.
- **OpenCode is invisible to hc's status tracking** (`status: null`,
  `turn: 0` forever), so `hc wait` never reports it finishing. spawn.sh
  detects its UI instead. Rely on its `hc send` report (it does send
  one) and `hc read --lines 0 <t>` (`esc interrupt` in the footer = busy).
- **agy asks before trusting a new folder and before every Bash command**,
  including its own `hc send` report ("cannot be unsent"), even in its
  default auto mode. spawn.sh exits 9 on the trust dialog
  (`hc keys <t> enter` accepts it for a folder you trust). Read each Bash
  approval and answer `1` (once); don't pick the "always allow" options
  without the operator's say-so. A startup banner ("Gemini 4 Hydrogen now
  available") can swallow the first task: `hc keys <t> escape`, then resend.
- **Use only the Go free models** (`go:*-free`), not OpenCode Zen's free
  `opencode/*-free` models. Those share one small free quota (exhausted
  in ~10 minutes on 2026-11-25), and several train on your data.
  Don't set `OPENCODE_DISABLE_FREE_MODELS=1` to hide them: it also hides
  and blocks the Go free models ("Model unavailable"), and it only takes
  effect for a fresh server (`--standalone` or a restarted `opencode service`).
- **Go and training:** Go refuses models that train on request data
  (`iceman-contributor-free`) because the org has "Allow paid endpoints
  that train on request data" turned off. Leave it off. OpenCode's docs
  list Hy4 Flash Free as zero-retention and Beam Free as no-training with
  30-day retention.
- Children often write logs to fixed `/tmp/` names (`/tmp/plan-tests.log`),
  which collide between parallel children. Ask for paths inside their cwd.
- **Deploying dandelion0 from inside herdr can kill you and your children.**
  `microvm.vms.herdr.restartIfChanged = true`, so a switch that changes
  the VM (templates, guest packages, the seeded agent docs) restarts
  `microvm@herdr`. Before deploying, finish your report and commit your
  work, and hand activation to a detached `systemd-run` on the host (see
  the infrastructure AGENTS.md). Strata-only changes don't restart the VM,
  but they do take Qwen offline for 4-9 minutes while it reloads.

## Qwen thinking level

pi's `--thinking off|low|medium|high` reaches the model through
`chat_template_kwargs` (`enable_thinking`, `reasoning_effort`; see
`~/.pi/agent/models.json`), and Strata honours it. Measured results are in
`references/qwen-thinking.md`. Summary:

- **Use `low` by default.** In the agentic benchmark every level produced
  correct code (all hidden tests passed), and `low` used the fewest output
  tokens (8.6k vs ~11k) and LLM calls.
- `off` was correct but took the most tool calls (32 vs 23) and the most
  wall time. On a raw question it skipped a required output line. Use it
  for trivial chores only.
- `high` can explode on a single question (23k reasoning tokens / 394 s
  vs ~2.3k / 46 s at medium, same answer). Avoid it unless low/medium
  fail.
- `medium` is fine. Its code was slightly tidier, but it's the one that
  looped after finishing.
- Strata's chat template defaults to `xhigh` (and maps `high` to it).
  Since 2026-11-24, strata-server.nix sets `reasoning_effort = "low"`
  (startup log: `[strata] thinking level: low`). A request with **no**
  thinking keys now gets low (verified: 1.9k tokens / 37 s, against 23k
  before). Any thinking key counts as naming a level: pi always sends
  one, so `--thinking` decides, and a raw request with
  `enable_thinking: true` but no `reasoning_effort` still gets xhigh. When
  you call the API directly, send `reasoning_effort` explicitly.
