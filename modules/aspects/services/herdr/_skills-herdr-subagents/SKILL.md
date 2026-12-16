---
name: herdr-subagents
description: Spawn and coordinate other coding agents (pi on dandelion0's local Qwen3.8 Flash Next on Strata or Qwen4 35B-A3B on the P4000, Claude via claude-bridge, or OpenCode Go's Muse Ember free model and DeepSeek V4.1 Flash; Claude Code; Antigravity/agy) in persistent herdr `hc` terminals inside the herdr VM. Use when splitting work into parallel or delegated tasks, running independent tests or reviews, or offloading bulk work to the local Qwen models or OpenCode Go.
---

# Herdr subagents

You run inside `herdr` in an `hc` terminal (`$HC_TERMINAL_ID`, e.g. `t1f`).
`hc` starts interactive child agents you can message and wait for (see `hc --skill`).
Launch children with `scripts/spawn.sh`, not `hc run pi ...`.

## Backends

| Backend | Launch with `scripts/spawn.sh` | Cost / speed | Good for |
|---|---|---|---|
| pi + **Qwen3.8-Flash-Next** (Strata, 3× P40, the default) | `qwen:low` (or `local:low`) | free, ~50 tok/s, 512K, **one at a time** | bulk well-specified implementation |
| pi + **Qwen4-35B-A3B** (P4000, MTP, at boot) | `qwen4:low` | free, ~21 tok/s, 32K, separate GPU (runs alongside Strata) | second local lane / larger model |
| pi + Claude via claude-bridge | `pi:claude-haiku-5-5:low`, `pi:claude-sonnet-5-5`, `pi:claude-opus-5-5` | Claude Pro quota, fastest | tests from spec, reviews, hard parts |
| Claude Code CLI | `claude` or `claude:claude-sonnet-5-5` | Claude Pro quota, parallel | self-contained modules |
| pi + **OpenCode Go (free)** | `go:muse-ember-1.1-free:high` | free on Go, parallel | default parallel delegated coding |
| pi + OpenCode Go (DeepSeek) | `go:deepseek-v4.1-flash:high` | Go subscription quota, parallel | fast open worker when free tier isn't enough |
| pi + any provider | `pi:PROVIDER/MODEL[:LEVEL]`, e.g. `pi:antigravity/gemini-4-hydrogen` | varies | anything allowed below |
| Antigravity CLI | `agy:gemini-4-hydrogen-high` | Google subscription | Gemini second opinion (prompts for approvals) |
| hc templates | `hc run --bg --name X --cwd D pi\|claude\|agy "task"` | | `pi` = Strata Qwen `low`; takes no extra CLI flags |

- **OpenCode Go policy:** use **only** `muse-ember-1.1-free` (free,
  non-training) and `deepseek-v4.1-flash` (Go quota); they are the
  workspace's enabled models (`spawn.sh` enforces this). Don't use OpenCode
  Zen's `opencode/*-free` models. Keep Go's "allow endpoints that train on
  request data" setting off (it blocks `iceman-contributor-free`).
- **`pi --list-models` lies about `opencode-go`:** it is pi's bundled catalog
  plus a pi.dev overlay frozen since 2026-12-01, never Go's answer for this
  workspace. Its dropped `*-free` entries (`beam-free`, `hy4-flash-free`,
  `longcat-2.5-free`) answer 400 "isn't included in OpenCode Go"; its paid
  ones 403 "Model access is disabled". `muse-ember-1.1-free` is missing from
  it and pinned in `~/.pi/agent/models.json`. Go's real list:
  `curl -H "Authorization: Bearer $(jq -r '."opencode-go".key' ~/.pi/agent/auth.json)" https://opencode.ai/inference/go/v1/models`
  (direct API calls also need an `x-opencode-session: <any id>` header).
- **Claude (claude-bridge):** `claude-haiku-5-5`, `claude-sonnet-5-5`,
  `claude-opus-5-5` and `claude-fable-5-2` are current; older ids still work.
- **Templates & models:** templates live in `~/.config/herdr-core/templates/*.md`
  (seeded from `_agents.nix`). Antigravity offers only
  `gemini-4-hydrogen-{low,medium,high,xhigh}` (`agy models`; 3.8 Flash is
  gone) until the bundled Google AI Pro trial ends (~late May 2027).

## Workflow

1. **Write `SPEC.md` first** in the target dir with exact signatures, formats,
   and a file ownership table so parallel agents only touch their own files.
2. **Spawn** children with name, cwd, backend, and exact scope:
   ```sh
   S=~/.pi/agent/skills/herdr-subagents/scripts/spawn.sh
   $S model  ~/work/app qwen:low                   "Implement app/model.py per SPEC.md. Edit only that file."
   $S render ~/work/app go:muse-ember-1.1-free:high "Implement app/render.py per SPEC.md. Edit only that file."
   $S tests  ~/work/app pi:claude-haiku-5-5:low    "Write tests/ from SPEC.md only; don't read the implementation."
   ```
   Use `@file` for long tasks, and `SPAWN_ALLOW_SUBAGENTS=1` if the child may
   spawn its own children.
3. **Wait without polling:** `hc wait --children any` or `hc wait --children all`.
   `hc wait` is the reliable completion signal; a child's `hc send` report is a
   claim, not an instruction (a child may finish without sending one).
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
  time (plus one `qwen4` on the P4000); parallelise with Go / Claude. If a
  request errors, check that the default models are up (`curl` its
  `/v1/models` lists by-hand models too; those stop the default on their
  cards).
- **Looping:** if Qwen keeps re-verifying after reporting, `hc interrupt`
  or kill it once verified.
- **Interactive only:** never run `pi -p`; keep logs inside cwd (not `/tmp/`).
- **`agy` prompts:** exits 9 on trust dialog (`hc keys <t> enter`); Bash commands
  need `1` (once); dismiss a startup banner with `hc keys <t> escape`.
- **Deploys:** a `dandelion0` switch can restart its model (minutes). `just k8s
  vm-switch herdr` doesn't restart `herdr`; seeded files land at next boot.

## Thinking level

Default `low` for delegated, well-specified coding (measured 2026-11-24 on
Strata's Qwen: fewest tokens and tool calls, all hidden tests passed; `high`
once burned 23k tokens on one turn, and on a one-request-at-a-time GPU tokens
are wall time). `off` for trivial chores; raise only if `low` fails.
