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
  Google login), `commandcode` (Command Code subscription through the
  `pi-commandcode-provider` extension) and `opencode-go` (the OpenCode
  Go subscription: use only `muse-ember-1.1-free` and
  `deepseek-v4.1-flash`, the models this workspace enables; every
  other model answers 403 or 400).
  The pi packages (the bridges, `pi-commandcode-provider` and the
  other extensions) are managed by this flake in
  `modules/aspects/services/herdr/_agents.nix` `piPackages` and
  seeded into `~/.pi/agent/settings.json`; a fresh home installs them
  from npm. `pi-commandcode-provider` is an unofficial community
  package, currently 0.8.10 and unpinned like the bridges: a fresh
  home installs the latest release and `pi update --extensions`
  tracks upstream, so review its releases and pin an exact version in
  `piPackages` if one breaks the catalog or auth. Logins are not in
  Nix or sops: Claude Code, agy and the pi bridges authenticate
  interactively once and keep their credentials in herdr's
  persistent home (`~/.pi/agent/auth.json` for the pi providers);
  never print or paste tokens.
- Command Code (`commandcode`):
  - Model ref: `commandcode/deepseek/deepseek-v4.1-flash` (provider
    `commandcode`, model id `deepseek/deepseek-v4.1-flash`; 1M
    context, reasoning efforts `off|low|high|max` — no `medium`).
    Use `high` by default; `spawn.sh` defaults it to `high` and
    rejects unsupported levels (`medium`).
  - Allowed-model policy: only `deepseek/deepseek-v4.1-flash` is
    enabled on Command Code. Its catalog lists ~60 models; ignore the
    rest (out of policy), and `spawn.sh` plus the Projects runner
    allowlist reject other `commandcode/*` model refs.
  - Plan requirement: inference needs a Command Code plan with
    **Provider API** access (the Go plan does not include API
    access). Denials answer `403 upgrade_required` (no API
    entitlement; the extension stops instead of falling back to
    `/alpha/generate`) or `403 MODEL_NOT_IN_PLAN` (model not in the
    plan). Login or quota success does not prove inference
    entitlement; check with a small request. Re-run `/login` (select
    Command Code) if the key is revoked or the account changed;
    credentials stay in `~/.pi/agent/auth.json` under `commandcode`.
  - Catalog cache: `~/.pi/agent/commandcode-models.json`, fetched from
    `https://api.commandcode.ai/provider/v1/models` on startup and
    refreshed in the background. `/commandcode-refresh` re-fetches it
    without restarting; `/commandcode-status` shows discovery state;
    `/commandcode-quota` shows plan, credits and 5h/weekly windows
    from undocumented alpha account endpoints (read-only; unavailable
    sections are reported, not zeroed).
  - Zero data retention (optional, off by default):
    `/commandcode-zdr on|off` writes `commandcode.enableZDR` to
    `settings.json` (or `CMD_ZDR=1` in the environment) and sends
    `x-cmd-zdr: 1`; verify the plan/model supports it (some models
    have no ZDR-capable upstream and fail instead).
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
