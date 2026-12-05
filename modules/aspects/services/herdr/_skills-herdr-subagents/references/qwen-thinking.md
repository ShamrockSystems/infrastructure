# Qwen3.8-Flash-Next (Strata) thinking-level measurements, 2026-11-24

## Raw API (single request, no contention)

After the low default was deployed (same day), the same prompt with no
thinking keys took 36.7 s, 1895 tokens, 3113 reasoning chars, and was correct.
Before it, unset meant xhigh (byte-identical to `high` below).


Prompt: write `interval_free(units, devices)` and state its output for a
42U example, ending with `RESULT: <literal>`.

| thinking | effort | time | completion tokens | reasoning chars | correct |
|---|---|---|---|---|---|
| off | — | 9.8 s | 502 | 0 | code right, **omitted the required RESULT line** |
| on | low | 38.8 s | 2026 | 3398 | yes |
| on | medium | 45.9 / 46.5 s | 2275 / 2501 | ~4.6k | yes (not deterministic) |
| on | high | 394.2 s | 23039 | 75808 | yes |

On a trivial question (list free units), off and low were right, while
medium and high both dropped one unit. That's single-sample noise, but a
reminder that thinking does not guarantee correctness. Unset effort
produced output byte-identical to `high`.

Throughput: ~45–58 tok/s single stream. Concurrency: 3 parallel requests of
1686 tokens finished at 37 s, 73 s and 110 s, so **Strata processes one
request at a time**.

## Agentic benchmark (pi agents, same task, separate git worktrees)

Task: `references/bench-task.txt` (add `Rack.free_runs()` and a
`--free --runs` CLI flag to rackviz, document in SPEC.md, add tests).
Grading: `references/bench-hidden-tests.py` (9 hidden tests, run from the
worktree root: `python3 path/to/bench-hidden-tests.py`).

The four ran concurrently on the serialised Strata, so wall times are
mostly queueing. Compare tokens and calls.

| thinking | own tests | hidden tests | LLM calls | tool calls | output tokens | first report |
|---|---|---|---|---|---|---|
| off | 90 OK | 9/9 | 27 | 32 | 10.7k | 1231 s |
| low | 81 OK | 9/9 | 22 | 23 | **8.6k** | 1194 s |
| medium | 80 OK | 9/9 | 23 | 25 | 11.1k* | 720 s |
| high | 85 OK | 9/9 | 27 | 29 | 11.4k | 1141 s |

\* includes post-completion looping (it hallucinated re-delivered tasks).

Conclusion: `low` is the best default for delegated, well-specified coding.
`off` compensates for missing reasoning with more tool round-trips. `high`
costs more for no measurable gain here and has a long-tail risk.

To re-run: create worktrees per level, start
`spawn.sh q-<level> <worktree> qwen:<level> @references/bench-task.txt`
**one at a time** for clean wall-clock numbers, then grade with the hidden
tests.
