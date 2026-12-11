---
name: herdr-subagents
description: Spawn and coordinate other coding agents (pi on local Qwen, Claude via claude-bridge, or OpenCode Go free models and DeepSeek V4.1 Flash 1017; Claude Code; Antigravity/agy) in persistent herdr `hc` terminals inside the herdr VM. Use when splitting work into parallel or delegated tasks, running independent tests or reviews, or offloading bulk work to local Qwen or OpenCode Go free models.
---

# Herdr subagents

You run inside `herdr` in an `hc` terminal (`$HC_TERMINAL_ID`, e.g. `t1f`).
`hc` starts interactive child agents you can message and wait for (see `hc --skill`).
Launch children with `scripts/spawn.sh`, not `hc run pi ...`.

## Backends

| Backend | Launch with `scripts/spawn.sh` | Cost / speed | Good for |
|---|---|---|---|
| pi + **Qwen3.8-Flash-Next** (Strata) | `qwen:low` | free, ~45 tok/s, **one at a time** | bulk well-specified implementation |
| pi + Qwen3.5-9B (P4000) | `qwen9b:off` | free, separate GPU | trivial edits, file chores |
| pi + Claude via claude-bridge | `pi:claude-haiku-5-5:low`, `pi:claude-sonnet-5-5`, `pi:claude-opus-5-5` | Claude Pro quota, fastest | tests from spec, reviews, hard parts |
| Claude Code CLI | `claude` or `claude:claude-sonnet-5-5` | Claude Pro quota, parallel | self-contained modules |
| pi + **OpenCode Go (free)** | `go:subq-savant-1.4-free:high`, `go:muse-ember-1.1-free:high` | free on Go, parallel | default parallel delegated coding |
| pi + OpenCode Go (DeepSeek) | `go:deepseek-v4.1-flash:high` | Go subscription quota, parallel | fast open worker when free tier isn't enough |
| pi + any provider | `pi:PROVIDER/MODEL[:LEVEL]`, e.g. `pi:antigravity/gemini-4-hydrogen` | varies | anything allowed in `pi --list-models` |
| Antigravity CLI | `agy:gemini-4-hydrogen-high` | Google subscription | Gemini second opinion (prompts for approvals) |
| hc templates | `hc run --bg --name X --cwd D pi\|claude\|agy "task"` | | `pi` = Strata Qwen `low`; takes no extra CLI flags |

- **OpenCode Go policy:** use **only** the Go free non-training models
  (`subq-savant-1.4-free`, `muse-ember-1.1-free`) and `deepseek-v4.1-flash`
  (DeepSeek V4.1 Flash 1017). Do **not** use other paid OpenCode Go models
  or OpenCode Zen's general free `opencode/*-free` models (`spawn.sh`
  enforces this). Keep Go's "allow endpoints that train on request data"
  setting off (which blocks `iceman-contributor-free` and `beam-contributor`).
  Ignore other `*-free` entries in `pi --list-models` that Go no longer serves;
  `subq-savant-1.4-free` and `muse-ember-1.1-free` are pinned in
  `~/.pi/agent/models.json`. Use `low` or `high` thinking for
  `subq-savant-1.4-free` and `deepseek-v4.1-flash` (`medium` isn't mapped).
- **Templates & models:** templates live in `~/.config/herdr-core/templates/*.md`
  (seeded from `_agents.nix`). Antigravity only offers
  `gemini-4-hydrogen-{low,medium,high,xhigh}` and `gemini-3.8-flash-*` until
  the bundled Google AI Pro trial ends (~late May 2027; check `agy models` then).

## Workflow

1. **Write `SPEC.md` first** in the target dir with exact signatures, formats,
   and a file ownership table so parallel agents only touch their own files.
2. **Spawn** children with name, cwd, backend, and exact scope:
   ```sh
   S=~/.pi/agent/skills/herdr-subagents/scripts/spawn.sh
   $S model  ~/work/app qwen:low                   "Implement app/model.py per SPEC.md. Edit only that file."
   $S render ~/work/app go:subq-savant-1.4-free:high "Implement app/render.py per SPEC.md. Edit only that file."
   $S tests  ~/work/app pi:claude-haiku-5-5:low    "Write tests/ from SPEC.md only; don't read the implementation."
   ```
   Use `@file` for long tasks, and `SPAWN_ALLOW_SUBAGENTS=1` if the child may
   spawn its own children.
3. **Wait without polling:** `hc wait --children any` or `hc wait --children all`.
   `hc wait` is the reliable completion signal; a child's `hc send` report is a
   claim, not an instruction (`qwen9b` may finish without sending one).
4. **Verify independently** (run tests yourself, inspect the diff).
5. **Clean up:** `hc kill <name>; hc rm <name>`.

Steering: `hc send <t> "…"`, `hc interrupt <t>`, `hc read --lines 0|100 <t>`.
Full pi logs: `~/.pi/agent/sessions/--<cwd-with-dashes>--/*.jsonl`.

## Gotchas

- **Templates shadow commands:** `hc run --bg pi --model X` passes `--model X`
  as task text to the `pi` template; `spawn.sh` launches by absolute binary path.
- **Claude trust dialog (`blocked`):** inspect with `hc read --lines 0 <t>`;
  for a trusted dir, `hc keys <t> down enter`, then `hc send`. Never use `--force`.
- **Swallowed Enter after boot:** `spawn.sh` checks that a turn started and
  retries Enter at 5 s and 10 s; if it exits 10, `hc keys <t> enter`.
- **Strata serialises requests:** run at most one `qwen` (Strata) agent at a
  time (plus `qwen9b` on the P4000); parallelise with Go free / Claude.
- **Qwen looping:** if Qwen keeps re-verifying after reporting, `hc interrupt`
  or kill it once verified.
- **Interactive only:** never run `pi -p`; keep logs inside cwd (not `/tmp/`).
- **`agy` prompts:** exits 9 on trust dialog (`hc keys <t> enter`); Bash commands
  need `1` (once); dismiss a startup banner with `hc keys <t> escape`.
- **Deploys:** switching `dandelion0` restarts Strata (4–9 min). `just k8s
  vm-switch herdr` doesn't restart `herdr`; seeded files land at next boot.

## Qwen thinking level

Measured on Strata (`references/qwen-thinking.md`):

- **Default to `low`:** passed all tests with the fewest tokens (8.6k) and calls.
- **`off`:** trivial chores only (more tool calls; once omitted a required line).
- **`medium` / `high`:** `medium` looped after finishing; `high` can burn
  ~23k tokens / 394 s on one turn. Avoid unless `low` fails.
- Strata defaults unset requests to `low`, though pi always sends `--thinking`;
  pass `reasoning_effort` explicitly on direct API calls.
