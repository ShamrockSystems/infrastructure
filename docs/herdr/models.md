# Models and providers

## Local LLM gateway (`dandelion0` LiteLLM)

- OpenAI-compatible base URL: `@llmBaseUrl@`
- API key file: `/run/secrets/llm-api-key`
- Models: `@strataModelId@` (3× Tesla P40,
  512K; one request at a time, so parallel agents queue) and
  `@qwen4ModelId@` (Quadro P4000, 32K, MoE cache + BF16
  engram + MTP), both up at boot. LiteLLM also lists the operator's
  by-hand models (Qwen3.5-9B on the P4000, `@dsv41ModelId@`,
  Inkling-2-Mini, the Qwen3.8-27B units); they answer only while
  the operator runs one, which stops the default holding its cards
  (Qwen4 on the P4000 runs beside Strata).

## Coding agents and hosted models

- Default model (pi, opencode, the `pi` and `opencode` hc templates):
  `dandelion0/@strataModelId@`.
- pi providers (`pi --list-models`): `dandelion0` (the local
  models above), `claude-bridge` (Claude through Claude Code's
  login, on the operator's Claude Pro quota), `antigravity` (agy's
  Google login) and `opencode-go` (the OpenCode Go subscription:
  use only `muse-ember-1.1-free` and `deepseek-v4.1-flash`, the
  models this workspace enables; every other model answers 403
  or 400).
  The bridges are pi packages the operator installed with
  `pi install`, not managed by this flake.
- `pi --list-models` is wrong for `opencode-go`: it shows pi's
  bundled catalog plus a stale pi.dev overlay, not what Go serves
  this workspace. Ignore its other entries (dropped `*-free` models,
  paid models the workspace disables). Go's own list:
  `https://opencode.ai/inference/go/v1/models` with the key.
  `muse-ember-1.1-free` is pinned in `~/.pi/agent/models.json`
  because pi's catalog lacks it.
- Free models: use only `opencode-go/muse-ember-1.1-free`. Don't use
  OpenCode Zen's `opencode/*-free` models (general free tier: small
  shared quota, several train on request data). Keep Go's "allow
  endpoints that train on request data" setting off (which blocks
  `iceman-contributor-free`).
- Claude (claude-bridge): `claude-haiku-5-5`, `claude-sonnet-5-5`,
  `claude-opus-5-5` and `claude-fable-5-2` are current; older ids still work.
- Gemini via Antigravity is limited to Gemini 4 Hydrogen
  (`gemini-4-hydrogen-{low,medium,high,xhigh}`; `agy models`, which
  no longer offers 3.8 Flash) until the operator's bundled Google
  AI Pro trial becomes paid (around May 2027).
- hc templates live in `~/.config/herdr-core/templates/*.md` (seeded
  from `_agents.nix`): `pi` = Strata Qwen `low`, `opencode` = local Qwen,
  `claude` = Claude Code, `agy` = Antigravity.
