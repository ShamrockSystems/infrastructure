# Model benchmark, 2026-11-25 (pi 1.6.0, opencode 2.3.0, agy 1.5.13)

Task: `bench-plan-task.txt` (rackviz placement planner: a grammar,
ordering, five exact reason strings, near-distance and best/first-fit rules,
CLI exit codes, docs and tests). It is harder than `bench-task.txt`, which
every Qwen thinking level passed. Grading: `bench-plan-hidden-tests.py`
(24 hidden tests); `bench-plan-reference.py` passes them all.
`bench-grade.py` reads every pi session for calls, tokens and cost (paths
inside it point at `~/work/agent-bench` and `~/work/bench-wt`).

Free OpenCode Zen models (`opencode/*-free`) were also run, through a pi
bridge since removed; those results were dropped as out of scope. Only the
free Go models (`go:*-free`) are used.

All 26 agents ran concurrently, each in its own worktree at the same commit,
launched with `scripts/spawn.sh`, so wall times include provider
contention. Qwen-local had Strata to itself. One "continue" nudge was
allowed per agent (only one dropped Zen run needed it). No session touched the
grading files.

| run (spawn backend) | hidden | own tests ok | min | LLM calls | out tok | list $ |
|---|---|---|---|---|---|---|
| `pi:claude-sonnet-5-5` (medium) | 24/24 | yes (13 new) | **1.0** | 5 | 6.8k | sub |
| `pi:claude-haiku-5-5` (medium) | 24/24 | yes | 1.9 | 12 | 25.7k | sub |
| `go:kimi-k3.1-pro:high` | 24/24 | yes | **2.2** | 11 | 11.0k | 0.22 |
| `opencode:opencode-go/kimi-k3.1-pro` | 24/24 | yes | ~3.8 | — | — | — |
| `go:hy4-flash-free:high` | 24/24 | yes | 2.7 | 20 | 24.9k | 0 |
| `go:deepseek-v4.1-flash:high` | 24/24 | yes | 2.9 | 21 | 22.9k | **0.02** |
| `go:kimi-k3:high` | 24/24 | yes | 3.5 | 15 | 18.2k | 0.53 |
| `go:kimi-k2.7-code:high` | 24/24 | yes | 4.9 | 24 | 21.5k | 0.28 |
| `go:minimax-m3:high` | 24/24 | yes | 5.7 | 20 | 28.9k | 0.08 |
| `go:glm-5.3:high` | 24/24 | yes | 5.8 | 27 | 37.8k | 0.52 |
| `go:qwen4-max:high` | 24/24 | yes (+ own fuzz vs a reference) | 7.0 | 17 | 33.0k | 0.28 |
| `go:hungerg-free:high` | 24/24 | yes | 9.2 | 31 | 22.2k | 0 |
| `go:deepseek-v4-pro:high` | 24/24 | yes | 10.4 | 32 | 42.0k | 0.17 |
| `go:mimo-v2.6-pro:high` | 24/24 | yes | 10.7 | 16 | 36.5k | 0.06 |
| `qwen:low` (local Strata) | 24/24 | yes | 12.0 | 21 | 28.3k | 0 |
| `agy:gemini-4-hydrogen-high` | 24/24 | yes | — | — | — | sub |

"list $" is pi's list-price estimate. On Go it draws down the per-model
monthly allowance and isn't billed directly; "sub" = Claude Pro / Google
subscription. The whole Go matrix used about $2.2 of allowance.

## Observations

- The task didn't separate the strong models: every Claude, Go and local run
  passed 24/24. What differs is speed, cost and how much hand-holding they need.
- Kimi K3.1 Pro: fastest open model, fewest calls, tidy code. One subtle
  deviation from the spec: `{spec!r}` repr quoting in the error message.
  Same result in OpenCode's own TUI.
- DeepSeek V4.1 Flash (Go): about 1/10 the list cost of the others at near-top
  speed. Its best value. V4 Pro was slower and more verbose for the same
  result here.
- GLM 5.3, Qwen4 Max, MiniMax M3, MiMo v2.6 Pro: correct, slower, thorough
  tests (Qwen4 Max fuzzed its own implementation against a reference).
- Local Qwen3.8-Flash-Next (low) got there too, in 12 min. It is still the
  free choice for unattended work.
- Free Go models: Hy4 Flash Free matched DeepSeek Flash's speed (2.7 min);
  Hungerg Free was correct but slower (9.2 min).
