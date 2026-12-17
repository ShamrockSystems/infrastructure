#!/usr/bin/env bash
# spawn.sh — start an interactive coding agent in a herdr (hc) terminal,
# wait for it to be ready, and hand it its first task.
#
# Usage:
#   spawn.sh <name> <cwd> <backend> <task-or-@file> [extra agent args...]
#
# backend:
#   qwen[:LEVEL]         pi on dandelion0 Qwen3.8-Flash-Next (Strata), LEVEL=off|low|medium|high (default low)
#   local[:LEVEL]        alias for qwen (the default local model)
#   qwen4[:LEVEL]        pi on dandelion0 Qwen4-35B-A3B (P4000, MTP)
#   qwen9b[:LEVEL]       pi on dandelion0 Qwen3.5-9B (P4000, by hand)
#   pi:MODEL[:LEVEL]     pi on claude-bridge MODEL, e.g. pi:claude-haiku-5-5:low;
#                        MODEL may be PROVIDER/MODEL for any pi provider (pi --list-models),
#                        e.g. pi:commandcode/deepseek/deepseek-v4.1-flash:high
#                        (Command Code allows only that model; thinking off|low|high|max, default high)
#   go:MODEL[:LEVEL]     pi on OpenCode Go: muse-ember-1.1-free or deepseek-v4.1-flash
#                        (default thinking: high)
#   claude[:MODEL]       Claude Code CLI, e.g. claude:claude-sonnet-5-5 (default: its configured model)
#   agy[:MODEL]          Antigravity CLI, e.g. agy:gemini-4-hydrogen-high
#
# Why this exists instead of `hc run pi "task"`:
#   * `hc run pi --model X` does NOT pass flags to pi: `pi` matches the hc
#     template of the same name and everything after it becomes the TASK TEXT.
#     We launch by absolute path so no template is matched.
#   * A send to a booting agent can be dropped and Claude Code opens a
#     workspace-trust dialog in unseen folders, so we `hc wait` for idle and
#     report a blocked dialog instead of typing into it.
#
# The task gets a footer telling the child who its parent is (the caller's
# $HC_TERMINAL_ID) and how to report back, and forbidding further agents
# unless SPAWN_ALLOW_SUBAGENTS=1. Prints the terminal's address as soon as
# the child's turn has STARTED; use `hc wait <addr>` / `hc wait --children`
# for completion.
set -euo pipefail

if [ $# -lt 4 ]; then
  sed -n '2,20p' "$0" >&2
  exit 64
fi

name=$1 cwd=$2 backend=$3 task=$4
shift 4
parent=${HC_TERMINAL_ID:?run this from inside an hc terminal}

[[ $task == @* ]] && task=$(<"${task#@}")
rule="do not start other agents."
[ "${SPAWN_ALLOW_SUBAGENTS:-0}" = 1 ] && rule="you may start agents only as the task above allows; clean them up."
task+=$'\n\n'"Scope rules: $rule When done or stuck, report with: hc send $parent \"<short summary; put long output in a file and give its path>\""

check_go_model() {
  case $1 in
    muse-ember-1.1-free|deepseek-v4.1-flash) ;;
    *)
      echo "disallowed opencode-go model: $1 (allowed: muse-ember-1.1-free, deepseek-v4.1-flash)" >&2
      exit 64
      ;;
  esac
}

check_commandcode_model() {
  case $1 in
    deepseek/deepseek-v4.1-flash) ;;
    *)
      echo "disallowed commandcode model: $1 (allowed: deepseek/deepseek-v4.1-flash)" >&2
      exit 64
      ;;
  esac
}

pi_bin=$(command -v pi)
claude_bin=$(command -v claude)
IFS=: read -r kind a b <<<"$backend"
case $kind in
  qwen|local) argv=("$pi_bin" --model dandelion0/Qwen3.8-Flash-Next-UD-IQ4_XS-Strata --thinking "${a:-low}") ;;
  qwen4)  argv=("$pi_bin" --model dandelion0/Qwen4-35B-A3B-UD-Q4_K_XL --thinking "${a:-low}") ;;
  qwen9b) argv=("$pi_bin" --model dandelion0/Qwen3.5-9B-UD-Q4_K_XL --thinking "${a:-low}") ;;
  pi)     m=${a:?pi:MODEL needed}; [[ $m == */* ]] || m=claude-bridge/$m
          level=${b:-medium}
          case $m in
            opencode/*)
              echo "disallowed provider: $m (use go:muse-ember-1.1-free or go:deepseek-v4.1-flash)" >&2
              exit 64
              ;;
            opencode-go/*) check_go_model "${m#opencode-go/}" ;;
            commandcode/*)
              check_commandcode_model "${m#commandcode/}"
              level=${b:-high}
              case $level in
                off|low|high|max) ;;
                *)
                  echo "disallowed commandcode thinking level: $level (allowed: off, low, high, max)" >&2
                  exit 64
                  ;;
              esac
              ;;
          esac
          argv=("$pi_bin" --model "$m" --thinking "$level") ;;
  go)     check_go_model "${a:?go:MODEL needed}"
          argv=("$pi_bin" --model "opencode-go/$a" --thinking "${b:-high}") ;;
  claude) argv=("$claude_bin"); [ -n "${a:-}" ] && argv+=(--model "$a") ;;
  agy)    argv=("$(command -v agy)"); [ -n "${a:-}" ] && argv+=(--model "$a") ;;
  *) echo "unknown backend: $backend" >&2; exit 64 ;;
esac

addr=$(hc run --bg --json --name "$name" --cwd "$cwd" -- "${argv[@]}" "$@" |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["address"])')

# Wait for the agent to finish booting (idle) or to need a human (blocked).
hc wait "$addr" --timeout 90 >/dev/null || true
state=$(hc get --json "$addr" | python3 -c '
import json,sys; d=json.load(sys.stdin); s=d.get("status") or {}
print(s.get("state") if isinstance(s,dict) else s)')

if [ "$state" = blocked ]; then
  echo "$addr is blocked on a dialog; task NOT sent. Inspect: hc read --lines 0 $addr" >&2
  echo "(Claude Code trust prompt for a folder you trust: hc keys $addr down enter; agy: hc keys $addr enter; then hc send $addr ...)" >&2
  exit 9
fi

status() {
  hc get --json "$addr" | python3 -c '
import json,sys; d=json.load(sys.stdin); s=d.get("status") or {}
print((s.get("state") if isinstance(s,dict) else s) or "none", d.get("turn", 0))'
}
read -r _ turn0 < <(status)
hc send "$addr" "$task" >/dev/null

# Observed with pi right after boot: the paste lands in the editor but the
# Enter is swallowed, leaving the task unsubmitted. Confirm the turn started;
# if not, press Enter once. (Bounded check, not a wait-for-work loop.)
# One Enter at 5 s was not always enough, so retry at 10 s.
for i in $(seq 15); do
  read -r st turn < <(status)
  { [ "$st" = working ] || [ "$turn" -gt "$turn0" ]; } && break
  { [ "$i" = 5 ] || [ "$i" = 10 ]; } && hc keys "$addr" enter >/dev/null
  sleep 1
done
if ! { [ "$st" = working ] || [ "$turn" -gt "$turn0" ]; }; then
  echo "$addr: task pasted but no turn started; inspect with: hc read --lines 0 $addr" >&2
  exit 10
fi
echo "$addr"
