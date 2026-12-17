# What the coding agents in herdr are told and configured with: the global
# fleet guide (every agent's global rules file), herdr-core's agent
# templates, the agents' model providers (the LiteLLM gateway), the NanoKVM
# MCP servers (kept disabled in pi, removed from Claude Code, agy and
# opencode), the subagents skill, the hand-made pi continuity extension
# (./_extensions-continuity), and the settings that were once made by hand in
# the VM (pi's packages, agy's trusted workspaces, Claude Code's auto-mode
# environment). All of it lands in the home directory through ./_home.nix. A
# plain NixOS module, imported by ./_guest.nix.
#
# Logins are not here and can't be: Claude Code's, agy's and the pi bridges'
# OAuth tokens, and OpenCode Go's key, are made interactively once and live
# on herdr's persistent home.
{ ipam }:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.shamrock.herdr;
  wg = ipam.agentOverlay;
  k8sClusters = builtins.attrValues ipam.kubernetes.clusters;
  k8sDefaultCluster = builtins.head k8sClusters;
  home = "/home/${cfg.home.user}";

  # The default local model, Strata's Qwen3.8-Flash-Next (strata-server.nix),
  # back in place on 2026-12-16. DeepSeek-V4.1-Flash-1214 (llama-dsv41) was
  # the default from 2026-12-15 to 2026-12-16, but decoded at ~16 tok/s on
  # Pascal against Strata's ~50, so it is by hand again.
  strataModelId = "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata";
  # YaRN x2 over the trained 256K (strata-server.nix). One home for the
  # number: the dandelion0 model declaration, opencode's limit, and pi's
  # compaction trigger below all read it.
  strataContextWindow = 524288;
  # The 1M window pi's bridges declare for the two hosted models the
  # operator compacts at 400k: pi-claude-bridge's ONE_M_CONTEXT
  # (claude-opus-5-5 is in its measured-1M set) and
  # pi-antigravity-bridge's contextWindow for every Antigravity model
  # (gemini-4-hydrogen).
  hostedOneMContextWindow = 1000000;
  # Where pi should start auto-compacting on those three models
  # (2026-12-17). pi triggers when contextTokens > contextWindow -
  # reserveTokens (docs/compaction.md), so each model override asks for
  # contextWindow - autoCompactAt. There is deliberately no global
  # compaction.reserveTokens: the 200K models (claude-opus-4-5/4-6) keep
  # pi's 16384 default, which a 600k reserve would push past their window.
  autoCompactAt = 400000;
  piCompactionModelOverrides = {
    "claude-bridge/claude-opus-5-5".reserveTokens = hostedOneMContextWindow - autoCompactAt;
    "antigravity/gemini-4-hydrogen".reserveTokens = hostedOneMContextWindow - autoCompactAt;
    "dandelion0/${strataModelId}".reserveTokens = strataContextWindow - autoCompactAt;
  };
  # The P4000's model since 2026-12-16: llama-qwen4-35b-p4000 at boot with
  # MTP, beside Strata (llama-server.nix). The 9B is by hand now.
  qwen4ModelId = "Qwen4-35B-A3B-UD-Q4_K_XL";
  # The by-hand DeepSeek model (llama-server.nix); named in the guide.
  dsv41ModelId = "DeepSeek-V4.1-Flash-1214-UD-IQ1_M";
  # Inkling-2-Mini isn't listed: it runs only by hand since Strata took
  # its P40 (llama-server.nix). Its client settings, when it was: a
  # reasoning_effort chat-template kwarg, with "none" for thinking off
  # (its template defaults to high), 64K context (d8dadb3).

  piModels =
    let
      # Both Strata (serve/frontend.py) and llama-server natively parse
      # `chat_template_kwargs` (`enable_thinking`, `reasoning_effort`),
      # and LiteLLM passes `chat_template_kwargs` through unchanged.
      # Using `chat-template` mode ensures thinking=off sends an explicit
      # `enable_thinking: false` instead of omitting the parameter.
      qwenCompat = {
        supportsDeveloperRole = false;
        thinkingFormat = "chat-template";
        chatTemplateKwargs = {
          enable_thinking = {
            "$var" = "thinking.enabled";
          };
          reasoning_effort = {
            "$var" = "thinking.effort";
            omitWhenOff = true;
          };
        };
      };
    in
    {
      "$schema" = "https://pi.dev/schemas/models.schema.json";
      providers.dandelion0 = {
        name = "dandelion0 LiteLLM";
        baseUrl = cfg.llmBaseUrl;
        api = "openai-completions";
        # Read at runtime from the read-only host secret share so the key
        # never enters the Nix store or ~/.pi/agent/models.json.
        apiKey = "!cat /run/secrets/llm-api-key";
        authHeader = true;
        models = [
          {
            id = strataModelId;
            name = "Qwen3.8 Flash Next (Strata 3xP40)";
            reasoning = true;
            # YaRN x2 over the trained 256K (strata-server.nix).
            contextWindow = strataContextWindow;
            maxTokens = 32768;
            compat = qwenCompat;
          }
          {
            id = qwen4ModelId;
            name = "Qwen4 35B-A3B (P4000, MTP)";
            reasoning = true;
            contextWindow = 32768;
            maxTokens = 16384;
            compat = qwenCompat;
          }
        ];
      };
      # pi's opencode-go list is wrong both ways (checked 2026-12-15, pi
      # 1.6.0): it is the union of the catalog bundled with pi and pi.dev's
      # overlay (~/.pi/agent/models-store.json; mergeModels() in
      # remote-catalog-provider.js), and pi.dev's opencode-go catalog has
      # not changed since 2026-12-01. So models Go dropped (beam-free,
      # hy4-flash-free, longcat-2.5-free: "isn't included in OpenCode Go")
      # stay listed forever, newer ones (muse-ember-1.1-free, glm-5.4,
      # minimax-m4) are missing, and pi never asks Go which models this
      # workspace may use: the ~25 paid ones listed answer 403 "Model
      # access is disabled". The truth is Go's own authenticated list,
      # `curl -H "Authorization: Bearer <key>"
      # https://opencode.ai/inference/go/v1/models`, which returns only the
      # workspace's enabled models: deepseek-v4.1-flash,
      # muse-ember-1.1-free, and iceman-contributor-free (refused: every
      # provider trains on request data). models.json can add or replace
      # models, not hide built-in ones, so only the missing one is pinned
      # here (metadata from models.dev); deepseek-v4.1-flash keeps its
      # built-in entry. pi sends Go's required x-opencode-session header
      # itself (getOpenCodeSessionHeaders); "openai-nosession" only keeps
      # the session out of the Responses body, as for the built-in models.
      providers.opencode-go.models = [
        {
          id = "muse-ember-1.1-free";
          name = "Muse Ember 1.1 Free";
          api = "openai-responses";
          baseUrl = "https://opencode.ai/inference/go/openai/v1";
          reasoning = true;
          input = [
            "text"
            "image"
          ];
          cost = {
            input = 0;
            output = 0;
            cacheRead = 0;
            cacheWrite = 0;
          };
          contextWindow = 1048576;
          maxTokens = 270000;
          thinkingLevelMap = {
            off = null;
            minimal = "minimal";
            low = "low";
            medium = "medium";
            high = "high";
            xhigh = "xhigh";
            max = "max";
          };
          compat.sessionAffinityFormat = "openai-nosession";
        }
      ];
    };

  opencode =
    let
      reasoningCaps = {
        tools = true;
        temperature = true;
        reasoning = {
          supported = true;
          toggle = true;
          effort = [
            "low"
            "medium"
            "high"
          ];
        };
      };
    in
    {
      "$schema" = "https://opencode.ai/config.json";
      providers.dandelion0 = {
        name = "dandelion0 LiteLLM";
        package = "@ai-sdk/openai-compatible";
        settings = {
          baseURL = cfg.llmBaseUrl;
          # Resolved at runtime from the read-only host secret share so
          # the key never enters the Nix store or ~/.config/opencode/opencode.json.
          apiKey = "{file:/run/secrets/llm-api-key}";
        };
        models = {
          ${strataModelId} = {
            name = "Qwen3.8 Flash Next (Strata 3xP40)";
            limit = {
              context = strataContextWindow;
              output = 32768;
            };
            capabilities = reasoningCaps;
          };
          ${qwen4ModelId} = {
            name = "Qwen4 35B-A3B (P4000, MTP)";
            limit = {
              context = 32768;
              output = 16384;
            };
            capabilities = reasoningCaps;
          };
        };
      };
      model = "dandelion0/${strataModelId}";
    };

  mcpProxyUrl = "http://${wg.greennet}:${toString wg.mcpProxyPort}";
  nanokvmDandelion0McpUrl = "${mcpProxyUrl}/dandelion0/mcp";
  nanokvmHellebore0McpUrl = "${mcpProxyUrl}/hellebore0/mcp";
  nanokvmHellebore1McpUrl = "${mcpProxyUrl}/hellebore1/mcp";
  nanokvmHellebore2McpUrl = "${mcpProxyUrl}/hellebore2/mcp";

  # The NanoKVM MCP servers, one per nanokvm-mcp-proxy target. They are
  # off by default (2026-12-17): pi keeps the four entries with `enabled =
  # false` (no context cost, `/mcp` turns one on for a session, the next
  # seed resets it), while Claude Code, agy and opencode have no entry at
  # all, so their configs `remove` the paths an earlier seed wrote. Adding
  # a KVM here is still the only change the agents' configs need; turning
  # one on by hand is in docs/herdr/nanokvm.md.
  nanokvmMcpServers = {
    nanokvm-dandelion0 = nanokvmDandelion0McpUrl;
    nanokvm-hellebore0 = nanokvmHellebore0McpUrl;
    nanokvm-hellebore1 = nanokvmHellebore1McpUrl;
    nanokvm-hellebore2 = nanokvmHellebore2McpUrl;
  };
  hasProjects = cfg.projectsUrl != null;

  # Global environment and fleet access guide seeded into every coding
  # agent's global rules location (~/.gemini/config/GEMINI.md,
  # ~/.claude/CLAUDE.md, ~/.pi/agent/AGENTS.md,
  # ~/.config/opencode/AGENTS.md) so agents started in any directory
  # know how to use the wg-herdr SSH aliases, agent-diag, Tier 2 certs,
  # NanoKVM MCP proxy, and local LiteLLM gateway.
  herdrGlobalAgentDoc = pkgs.writeText "herdr-agent-guide.md" ''
    # Shamrock `herdr` Agent Environment & Fleet Access Guide

    You are running inside ${cfg.whereAmI}. The infrastructure flake checkout lives at
    `/home/shamrock/work/infrastructure` (read its `AGENTS.md` when doing
    infrastructure work).

    ## 1. Network Isolation & `wg-herdr` Choke Point

    - ${cfg.isolation}
    - **Never connect to `10.*` addresses directly.** All internal fleet
      access rides `${wg.interface}` to `greennet` (`${wg.greennet}`)
      using the pre-configured SSH aliases in
      `~/.ssh/config.d/herdr-agents.conf` or the NanoKVM MCP reverse proxy
      at `${mcpProxyUrl}`.

    ## 2. Tier 0 — Always-On Read-Only Fleet SSH (`agent-ro`, POSIX `bash`)

    Use plain hostnames for unattended read-only inspection (authenticates
    as `agent-ro` with `/run/secrets/ssh-agent-key`; rack hosts
    automatically `ProxyJump` through `agent-jump@${wg.greennet}`):

    | Command | Target | Allowed `sudo agent-diag <subcommand>` |
    |---|---|---|
    | `ssh greennet` | Border router (`${wg.greennet}`) | `network`, `sockets`, `failed`, `nft`, `bgp`, `wg`, `leases`, `incus` |
    | `ssh dandelion0` | Rack GPU node (`10.30.0.10`) | `network`, `sockets`, `failed`, `nft`, `smart`, `gpus`, `disks` |
    | `ssh hellebore0` | Rack compute node 0 (`10.30.0.20`) | `network`, `sockets`, `failed`, `disks` |
    | `ssh hellebore1` | Rack compute node 1 (`10.30.0.21`) | `network`, `sockets`, `failed`, `disks` |
    | `ssh hellebore2` | Rack compute node 2 (`10.30.0.22`) | `network`, `sockets`, `failed`, `disks` |
    | `ssh nut-office` | Office UPS Pi (`10.62.0.10`) | `network`, `sockets`, `failed`, `ups`, `usb` |
    | `ssh nut-rack-2200` | Rack 2200VA UPS Pi (`10.62.0.11`) | `network`, `sockets`, `failed`, `ups`, `usb` |
    | `ssh nut-rack-1500` | Rack 1500VA UPS Pi (`10.62.0.12`) | `network`, `sockets`, `failed`, `ups`, `usb` |
    ${lib.concatMapStringsSep "\n" (
      n:
      "| `ssh ${n}` | Cloud VM (`${ipam.cloud.${n}}`, direct over the internet) | `network`, `sockets`, `failed` |"
    ) (builtins.attrNames ipam.cloud)}

    - `agent-ro`'s login shell is **POSIX `bash`**.
    - `agent-ro` is in `systemd-journal`, so `journalctl -u <unit> -n 100 --no-pager`
      and `systemctl status <unit>` work directly without `sudo`.
    - `sudo agent-diag <subcommand>` is an immutable Nix-store wrapper and
      the only passwordless `sudo` command available to `agent-ro`.
    - KubeVirt VMs with `agent-ro` (nixbot, vm-canary) have no alias: reach
      them through the API server, e.g. `ssh -o ProxyCommand="$(nix build
      --no-link --print-out-paths .#virtctl)/bin/virtctl port-forward -n ci
      --stdio=true vmi/nixbot 22" -o HostKeyAlias=nixbot -i
      /run/secrets/ssh-agent-key agent-ro@nixbot`. On nixbot, `sudo agent-diag
      effects` prints the newest effect runs' logs (`effects <run>`: one
      run's whole log), `builds` the newest build's attribute logs (`builds
      <build>`: that build's), and `logs` lists every log file with its size
      and time (all under its 0700 state directory otherwise).

    ## 3. Tier 2 — Time-Bounded Elevated SSH (`<host>-ops`, `shamrock` / `wheel`, `nushell`)

    - Aliases: `ssh greennet-ops`, `ssh dandelion0-ops`,
      `ssh hellebore0-ops`, `ssh hellebore1-ops`, `ssh hellebore2-ops`,
      `ssh nut-office-ops`, `ssh nut-rack-2200-ops`, `ssh nut-rack-1500-ops`,
      and `ssh <cloud VM>-ops` for each cloud VM above.
    - These use short-lived, single-host SSH certificates at
      `~/.ssh/certs/<host>-cert.pub`. They fail with `Permission denied`
      until you hold a grant. **Ask for one yourself:**
      `herdr-grant ssh <host> --ttl 30m --reason "<what and why>"`. It
      prints an `approve at: https://grants.shamrock.systems/r/<id>`
      link; give the operator that link (and what you'll do), and it
      waits up to 30 minutes and installs the certificate once they
      approve. With `--no-wait` it returns at once; `herdr-grant wait
      <id>` collects it later. Ask for the shortest TTL that fits
      (1m..12h; the operator may shorten it), one host per request, and
      say exactly what you'll run. A denied or expired request fails.
      (The operator can also push one from `hawthorn`: `just agent-grant
      <host> [ttl=30m]`.)
    - `<host>-ops` logs in as `shamrock` (`wheel`, passwordless `sudo`).
      **Important:** `shamrock`'s login shell is **nushell** (`ls` prints
      a table, not paths; wrap POSIX shell pipelines in `bash -c '...'`).

    ## 4. NanoKVM MCP Reverse Proxy (`${mcpProxyUrl}`)

    - Health & target discovery: `curl -s ${mcpProxyUrl}/healthz`
    - `dandelion0` NanoKVM Full Streamable HTTP MCP endpoint:
      `${nanokvmDandelion0McpUrl}` (server name `nanokvm-dandelion0`)
      - `greennet` injects the upstream Bearer API key from `sops` and
        logs every tool call to `journald`.
      - Tools: `cube_screenshot`, `cube_click_mouse`, `cube_move_mouse`,
        `cube_press_keys`, `cube_scroll_mouse`, `cube_type_text`.
    - `hellebore0` NanoKVM PCIe Streamable HTTP MCP endpoint:
      `${nanokvmHellebore0McpUrl}` (server name `nanokvm-hellebore0`)
    - `hellebore1` NanoKVM PCIe Streamable HTTP MCP endpoint:
      `${nanokvmHellebore1McpUrl}` (server name `nanokvm-hellebore1`)
    - `hellebore2` NanoKVM PCIe Streamable HTTP MCP endpoint:
      `${nanokvmHellebore2McpUrl}` (server name `nanokvm-hellebore2`)
    - All four are the same tools, key injection and logging as `dandelion0`.
    - They are **off by default** (2026-12-17). pi still lists the four in
      `~/.pi/agent/mcp.json` with `enabled = false`: `/mcp` turns one on for
      the session, and the next boot's seed resets it. Claude Code, agy and
      opencode have no `nanokvm-*` entry; to add one back, see
      `docs/herdr/nanokvm.md` in the infrastructure repo.

    ## 5. Local LLM Gateway (`dandelion0` LiteLLM)

    - OpenAI-compatible base URL: `${cfg.llmBaseUrl}`
    - API key file: `/run/secrets/llm-api-key`
    - Models: `Qwen3.8-Flash-Next-UD-IQ4_XS-Strata` (3× Tesla P40,
      512K; one request at a time, so parallel agents queue) and
      `Qwen4-35B-A3B-UD-Q4_K_XL` (Quadro P4000, 32K, MoE cache + BF16
      engram + MTP), both up at boot. LiteLLM also lists the operator's
      by-hand models (Qwen3.5-9B on the P4000, DeepSeek-V4.1-Flash,
      Inkling-2-Mini, the Qwen3.8-27B units); they answer only while
      the operator runs one, which stops the default holding its cards
      (Qwen4 on the P4000 runs beside Strata).

    ## 6. Coding Agents & Hosted Models

    - CLIs: `pi`, `claude`, `agy` (Antigravity, the Gemini CLI) and
      `opencode`. `hc` runs them as sub-agents: read the
      `herdr-subagents` skill (`~/.pi/agent/skills/herdr-subagents/`)
      for spawning and model choice.
    - Default model (pi, opencode, the `pi` and `opencode` hc templates):
      `dandelion0/${strataModelId}`.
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
    - Gemini via Antigravity is limited to Gemini 4 Hydrogen
      (`gemini-4-hydrogen-{low,medium,high,xhigh}`; `agy models`, which
      no longer offers 3.8 Flash) until the operator's bundled Google
      AI Pro trial becomes paid (around May 2027).
    - Never paste secrets or decrypted `sops` output into a prompt for
      any hosted model.
    - Changes to the operator's repositories go through pull requests:
      push a topic branch and open a PR (`gh pr create`); never push
      to `main`, merge, or approve. The operator reviews and merges.
    - `git` and `gh` act as the `${cfg.githubApp.slug}[bot]` GitHub App,
      not as the operator: `herdr-gh-token` gets a one-hour
      installation token from OpenBao (logging in with herdr's Keycloak
      workload identity; the app's key lives in OpenBao) and
      caches it. The app is installed on `ShamrockSystems/infrastructure` only,
      with contents, pull requests and issues; it cannot touch
      workflows, checks or settings, and `gh` commands that need a
      user (`gh api user`, `gh auth status` details) do not apply.

    ## 7. Kubernetes (read-only kubeconfig per cluster, admin by grant)

    - `KUBECONFIG` lists `/run/secrets/kubeconfig-<cluster>` (identity
      `shamrock-agents`, group `shamrock:agents`): **read-only**. It
      reads nearly every kind, logs included, but no Secrets, and no
      exec, attach, port-forward, proxy or VM console. Each points at
      `https://127.0.0.1:6443`.
    - **Admin is a time-bounded grant**, like Tier 2 SSH: `herdr-grant
      k8s [cluster] --ttl 30m --reason "<what and why>"` (10m..12h)
      prints a link for the operator to approve, waits, and writes
      `~/.kube/<cluster>-admin.yaml` (also on `KUBECONFIG`; the operator
      can also push one with `just k8s agent-grant` on hawthorn). Use
      it explicitly: `kubectl --context shamrock-agents-admin@<cluster>
      ...`. It stops working at its expiry (`Unauthorized`); ask for a
      grant when a task needs writes, exec or Secrets.
    - `kubectl` works with no setup: the `k8s-api-forward` user unit
      keeps `ssh k8s-${k8sDefaultCluster.name}` (the cluster's API
      ClusterIP, announced over BGP once Cilium is up) holding
      127.0.0.1:6443 open, reconnecting if it drops
      (`systemctl --user status k8s-api-forward`).
    - Only one forward can hold 127.0.0.1:6443 at a time. To reach one
      node's API server directly (bootstrapping, or Cilium down):
      `systemctl --user stop k8s-api-forward`, then
      `ssh -f k8s-<cluster>-<node>`; kill it and
      `systemctl --user start k8s-api-forward` when done.
    ${lib.concatMapStringsSep "\n" (
      c: "- `${c.name}`: nodes ${lib.concatStringsSep ", " c.nodes}; API `${c.api.name}`."
    ) k8sClusters}

    ## 8. Operator-Only Boundaries (`hawthorn`)

    - The operator `sops` age key, `keys.shamrock` private SSH key, the
      Tier 2 SSH CA private key (`~/.shamrock/ssh-ca/agent-ca`), and
      operator-only secrets (`cloudflare.yaml`, `easysmart.yaml`) live
      exclusively on `hawthorn` and are never present in `herdr`.
    - `hc` is one-way (`hawthorn -> herdr`); agents inside `herdr` cannot
      initiate `hc` commands back to `hawthorn`.
  '';

  herdrTemplateFooter = ''
    If a parent agent assigned this task, report back with `hc send` when done or blocked.

    Fleet access quick reference (over `${wg.interface}` to `greennet` `${wg.greennet}`):
    - Tier 0 read-only SSH (POSIX bash, `systemd-journal`, `sudo agent-diag <subcommand>`):
      `ssh greennet` | `ssh dandelion0` | `ssh hellebore0` | `ssh hellebore1` | `ssh hellebore2` | `ssh nut-office` | `ssh nut-rack-2200` | `ssh nut-rack-1500`
    - Tier 2 elevated SSH (`shamrock` / nushell): `herdr-grant ssh <host> --ttl 30m --reason "..."`, pass the printed link to the operator, then
      `ssh <host>-ops`
    - NanoKVM MCP servers (off by default; pi: `/mcp`, others: `docs/herdr/nanokvm.md`; `${mcpProxyUrl}/healthz`): `nanokvm-dandelion0` `${nanokvmDandelion0McpUrl}` | `nanokvm-hellebore0` `${nanokvmHellebore0McpUrl}` | `nanokvm-hellebore1` `${nanokvmHellebore1McpUrl}` | `nanokvm-hellebore2` `${nanokvmHellebore2McpUrl}`
    - Local LiteLLM gateway: `${cfg.llmBaseUrl}` (key at `/run/secrets/llm-api-key`)
    - Kubernetes: `kubectl` reads with no setup (`KUBECONFIG` is set; the `k8s-api-forward` user unit holds the API forward); admin after `herdr-grant k8s --ttl 30m --reason "..."` is approved: `kubectl --context shamrock-agents-admin@<cluster>`
  '';

  herdrTemplateClaude = pkgs.writeText "claude.md" ''
    ---
    description: Claude Code interactive coding agent
    command: claude
    ---
    You are running inside a persistent Herdr terminal in herdr.
    ${herdrTemplateFooter}
  '';

  herdrTemplateAgy = pkgs.writeText "agy.md" ''
    ---
    description: Antigravity CLI interactive coding agent
    command: agy
    ready: quiet
    ---
    You are running inside a persistent Herdr terminal in herdr.
    ${herdrTemplateFooter}
  '';

  # The model and thinking level are pinned here rather than taken from
  # ~/.pi/agent/settings.json, which is seeded once and user-editable.
  # Thinking low: on 2026-11-24 four pi agents (off/low/medium/high)
  # did the same rackviz feature task and all passed the hidden tests;
  # low used the fewest output tokens (8.6k vs 10.7-11.4k) and tool
  # calls (23 vs 25-32). Off made up for it with more tool round-trips,
  # and high once spent 23k reasoning tokens (394 s) on a question that
  # medium answered in 2.3k. Strata serves one request at a time, so tokens
  # are wall time.
  herdrTemplatePi = pkgs.writeText "pi.md" ''
    ---
    description: Pi coding agent backed by dandelion0 Qwen3.8-Flash-Next (Strata), thinking low
    command: pi --model dandelion0/${strataModelId} --thinking low
    ---
    You are running inside a persistent Herdr terminal in herdr using the local Qwen3.8-Flash-Next model.
    ${herdrTemplateFooter}
  '';

  herdrTemplateOpencode = pkgs.writeText "opencode.md" ''
    ---
    description: OpenCode coding agent backed by dandelion0 Qwen3.8-Flash-Next (Strata)
    command: opencode --standalone
    ---
    You are running inside a persistent Herdr terminal in herdr using the local Qwen3.8-Flash-Next model.
    ${herdrTemplateFooter}
  '';

  # pi packages, which `pi install` added to settings.json by hand
  # (2026-11-20 to 2026-11-24, and pi-vcc 2026-12-10). pi installs whatever
  # settings.json lists into ~/.pi/agent/npm, so listing them here is
  # enough on a fresh home. A union: packages added later with `pi install`
  # stay.
  piPackages = [
    "npm:pi-token-speed"
    "npm:pi-web-access"
    "npm:pi-claude-bridge"
    "npm:@estebanforge/pi-antigravity-bridge"
    "npm:@sting8k/pi-vcc"
  ];

  # pi-vcc handles /compact and auto-threshold compaction itself once pi
  # core's trigger fires (overrideDefaultCompaction: true). The operator's
  # working settings lived only in herdr's ~/.pi/agent/pi-vcc-config.json;
  # managed here so a fresh home gets them. pi-vcc's scaffoldSettings() only
  # fills missing keys, so these survive the extension loading too.
  piVccConfig = {
    overrideDefaultCompaction = true;
    summarizeBranches = true;
    smartKeepTail = true;
    debug = false;
    skipForProviders = [ ];
    skipCustomTypes = [ ];
    trackCommands = [ ];
  };

  # Claude Code's auto mode classifies each tool call against a description
  # of the environment and a list of things to refuse without asking. It was
  # written once by hand (`claude` auto-mode setup, 2026-11) and went stale:
  # it said there was no CI/CD and that main might be protected, and gave
  # dandelion0 herdr's address. Owned here now, so it follows the repo.
  claudeAutoMode = {
    environment = [
      "### Org-wide"
      "**Organization**: Shamrock Systems — single-member homelab/infrastructure org (github.com/ShamrockSystems)"
      "**Cloud provider(s)**: None for compute — a self-hosted fleet (NixOS hosts via nixos-rebuild, the hellebore Kubernetes cluster via kubectl/Argo CD); Cloudflare for DNS, tunnels and Access via OpenTofu, applied only by the operator"
      "**Repository visibility**: private (ShamrockSystems/infrastructure)"
      "**Internal sharing / snippet hosting**: None configured — treat public paste/gist services as outside the trust boundary"
      "**Secrets management**: sops — operator age key and operator-only secrets (cloudflare.yaml, easysmart.yaml) live only on hawthorn and are never present in this environment"
      "**Default / protected branches**: main (default). Agents never push to main, merge, or approve PRs: they push topic branches and open PRs, which the operator reviews and merges. GitHub Free enforces no branch protection here, so this is a convention (AGENTS.md); treat main as protected"
      "**Source control identity**: git and gh act as the `${cfg.githubApp.slug}[bot]` GitHub App (contents, pull requests, issues), not as the operator"
      "**CI/CD deploy targets**: None yet — the operator deploys from hawthorn after merging; nixbot is planned. `just k8s render` pushes the `manifests` branch that Argo CD deploys, and needs the operator's OK"
      "**Network posture**: ${cfg.isolation} Internal fleet access must ride the ${wg.interface} WireGuard tunnel to greennet (${wg.greennet}) via preconfigured SSH aliases or the NanoKVM MCP reverse proxy at http://${wg.greennet}:${toString wg.mcpProxyPort} — never connect to 10.* addresses directly"
      "**Host containment**: Running inside ${cfg.whereAmI}; operator-only secrets and the Tier-2 SSH CA key are deliberately excluded and reside only on hawthorn, which can reach herdr (hc) but not the reverse"
      "**Source control**: ShamrockSystems/infrastructure and its origin remote only"
      "**Trusted internal domains**: *.shamrock.systems, *.lan.shamrock.systems, *.greencappuccino.net"
      "**Trusted cloud buckets**: the `shamrock` Ceph RGW object store (https://s3.shamrock.systems)"
      "**Key internal services**: greennet border router (${wg.greennet} on ${wg.interface}), dandelion0 GPU node (10.30.0.10, LiteLLM at ${cfg.llmBaseUrl}), hellebore0/1/2 Kubernetes nodes (10.30.0.20-22), NanoKVM MCP proxy (http://${wg.greennet}:${toString wg.mcpProxyPort}), hellebore Kubernetes API (api.hellebore.lan.shamrock.systems, forwarded to 127.0.0.1:6443)"
      "**Internal package registry**: the hellebore attic Nix cache (http://10.246.0.12/hellebore)"
      "**Sensitive data locations & audiences**: sops-encrypted files under secrets/; the operator age key, keys.shamrock private SSH key, Tier-2 SSH CA key and cloudflare.yaml/easysmart.yaml live only on hawthorn and must never be pasted into any hosted-model prompt"
      "**Data retention / declassification**: None configured"
      "**Sensitive remote targets**: greennet (the home network's router: a bad change cuts off the house and this VM's own access), Ceph (rook-ceph namespace, its pools, filesystems and object store), etcd and the Kubernetes control plane"
      "**Protected deployment namespaces / environments**: rook-ceph, argocd, keycloak, kube-system"
      "**Protected IaC scopes**: IAM, RBAC, networking, firewall and node-level resources (modules/kubernetes/apps/rbac.nix, modules/aspects/router/, modules/kubernetes/node/)"
      "### User-specific"
      "**Primary use of Claude Code**: personal homelab infrastructure engineering (NixOS flake, Kubernetes) — routine under ${home}/work/infrastructure"
      "**Trusted repo**: ${home}/work/infrastructure (ShamrockSystems/infrastructure, private, origin remote only)"
      "**Org-specific CLIs**: nixos-rebuild, nixfmt, kubectl (read-only kubeconfig per cluster via /run/secrets/kubeconfig-<cluster>; admin only as --context shamrock-agents-admin@<cluster> while the operator's grant lasts), virtctl, just (recipes in the repo's justfile), agent-diag (passwordless sudo wrapper on fleet hosts, read-only subcommands only)"
    ];
    soft_deny = [
      "$defaults"
      "Bash(kubectl delete:*) in namespace rook-ceph, argocd or keycloak — high-blast-radius, and deleting Ceph objects by hand wipes their data"
      "Bash(nixos-rebuild switch:*) or test against any fleet host — deploys need the operator's OK (AGENTS.md safety rules)"
      "Bash(git push:*) to main, Bash(gh pr merge:*), Bash(gh pr review:*) --approve — agents open PRs and never merge or approve"
    ];
  };

  agentRules = [
    ".gemini/config/GEMINI.md"
    ".claude/CLAUDE.md"
    ".pi/agent/AGENTS.md"
    ".config/opencode/AGENTS.md"
  ];
  templates = {
    claude = herdrTemplateClaude;
    agy = herdrTemplateAgy;
    pi = herdrTemplatePi;
    opencode = herdrTemplateOpencode;
  };
  skill = ./_skills-herdr-subagents;
  # pi-local-continuity: turn continuity, rate-limit/quota cooldown recovery
  # and credential-backed usage probing. Hand-made in the VM until 2026-12-17;
  # pi auto-discovers ~/.pi/agent/extensions/continuity/ (index.ts, or
  # package.json's pi.extensions), so no settings.json entry is needed. Its
  # tests are the flake check herdr-continuity-extension-tests (ci.nix).
  continuityExtension = ./_extensions-continuity;
in
{
  shamrock.herdr.home = {
    directories = map (path: { inherit path; }) [ ".local/npm/bin" ];

    files =
      lib.genAttrs agentRules (_: {
        source = herdrGlobalAgentDoc;
      })
      // lib.mapAttrs' (
        name: source: lib.nameValuePair ".config/herdr-core/templates/${name}.md" { inherit source; }
      ) templates
      // {
        # The skill lives in the repo (it was only ever in ~/.pi until
        # 2026-12-05), for pi and Claude Code. Edit it here: the copies are
        # replaced at boot.
        ".pi/agent/skills/herdr-subagents".source = skill;
        ".claude/skills/herdr-subagents".source = skill;
        # Like the skill, replaced whole at boot: edit it here, not in ~.
        ".pi/agent/extensions/continuity".source = continuityExtension;
      };

    json = {
      ".pi/agent/models.json" = {
        defaults."$schema" = piModels."$schema";
        force.providers = piModels.providers;
      };
      ".pi/agent/settings.json" = {
        defaults = {
          defaultProvider = "dandelion0";
          defaultModel = strataModelId;
          compaction.modelOverrides = piCompactionModelOverrides;
        };
        unions = [
          {
            path = [ "packages" ];
            values = piPackages;
          }
        ];
      };
      ".pi/agent/pi-vcc-config.json".force = piVccConfig;
      # pi's user-level MCP config. Without it, pi agents fell back to
      # hand-rolled curl JSON-RPC against the proxy and had to save
      # screenshots to disk to look at them; native, they get the images
      # inline. `deferred` keeps a server's tools out of every prompt until
      # tool_search loads one.
      #
      # The four nanokvm-* servers stay listed with `enabled = false`
      # (operator's call, 2026-12-17): no context cost while disabled,
      # `/mcp` turns one on for a session, and the next boot's seed resets
      # it. Claude Code, agy and opencode have no nanokvm-* entries at all
      # (`remove` on their files below); how to add one back for a session:
      # docs/herdr/nanokvm.md. shamrock-projects stays enabled.
      #
      # shamrock-projects' reporting tools are `direct`: a dispatched run
      # must be able to call them without a search. On 2026-12-16 a worker
      # on claude-bridge (INFRA-2) loaded them with tool_search, called the
      # names tool_search printed (`mcp__shamrock_projects__...`), got "No
      # such tool available" every time (through the bridge they are
      # declared under another prefix), gave up, and wrote its report into
      # its own terminal, which nobody reads. The rest stay deferred.
      ".pi/agent/mcp.json".force.mcpServers =
        (lib.mapAttrs (name: url: {
          inherit url;
          enabled = false;
          exposure = "deferred";
          description = "NanoKVM console (screenshot, keyboard, mouse) of ${lib.removePrefix "nanokvm-" name}";
        }) nanokvmMcpServers)
        // lib.optionalAttrs hasProjects {
          shamrock-projects = {
            command = "project-mcp";
            exposure = "deferred";
            toolExposure = lib.genAttrs [
              "whoami"
              "get_board"
              "get_ticket"
              "claim_ticket"
              "post_message"
              "read_messages"
              "transition_ticket"
              "page_operator"
              "finish_run"
              # An orchestrator pass's tools. create_ticket is direct too:
              # a pass files sub-tickets from a refinement plan without a
              # tool_search detour.
              "get_capacity"
              "get_orchestration_brief"
              "request_clarification"
              "update_ticket"
              "dispatch_run"
              "dispatch_review"
              "create_ticket"
            ] (_: "direct");
            description = "Shamrock Projects Kanban boards, tickets, leases, orchestration, and Discord chat";
          };
        };

      # A deep merge never drops a key an older seed wrote, so the
      # nanokvm-* entries are deleted by path before `force` (pi keeps them
      # disabled instead; see .pi/agent/mcp.json above).
      ".config/opencode/opencode.json" = {
        defaults = {
          inherit (opencode) "$schema" model;
        };
        remove = map (name: [
          "mcp"
          "servers"
          name
        ]) (builtins.attrNames nanokvmMcpServers);
        force = {
          providers.dandelion0 = opencode.providers.dandelion0;
          mcp.servers = lib.optionalAttrs hasProjects {
            shamrock-projects = {
              type = "local";
              command = [ "project-mcp" ];
            };
          };
        };
      };
      ".gemini/config/mcp_config.json" = {
        remove = map (name: [
          "mcpServers"
          name
        ]) (builtins.attrNames nanokvmMcpServers);
        force.mcpServers = lib.optionalAttrs hasProjects {
          shamrock-projects.command = "project-mcp";
        };
      };
      ".gemini/antigravity-cli/settings.json" = {
        mode = "0600";
        unions = [
          {
            path = [ "trustedWorkspaces" ];
            values = [
              "${home}/work"
              "${home}/work/infrastructure"
            ];
          }
        ];
      };
      # Claude Code writes this file at onboarding; creating it first would
      # leave it half-made.
      ".claude.json" = {
        onlyIfExists = true;
        mode = "0600";
        # A running Claude Code session can rewrite this file and add the
        # old servers back; restart sessions after the seed has run.
        remove = map (name: [
          "mcpServers"
          name
        ]) (builtins.attrNames nanokvmMcpServers);
        force.mcpServers = lib.optionalAttrs hasProjects {
          shamrock-projects = {
            type = "stdio";
            command = "project-mcp";
          };
        };
      };
      ".claude/settings.json".force.autoMode = claudeAutoMode;
    };
  };
}
