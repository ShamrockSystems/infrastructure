# What the coding agents in herdr are told and configured with: the global
# fleet guide (every agent's global rules file), the fleet docs seeded to
# ~/.config/herdr/docs/ (repo docs/herdr/*.md filled with pkgs.replaceVars),
# herdr-core's agent templates, the agents' model providers (the LiteLLM
# gateway), the NanoKVM MCP servers (kept disabled in pi, removed from
# Claude Code, agy and opencode), the subagents skill, the hand-made pi
# continuity extension (./_extensions-continuity), and the settings that were
# once made by hand in the VM (pi's packages, agy's trusted workspaces, Claude
# Code's auto-mode environment). All of it lands in the home directory
# through ./_home.nix. A plain NixOS module, imported by ./_guest.nix.
#
# Logins are not here and can't be: Claude Code's, agy's and the pi bridges'
# OAuth tokens, OpenCode Go's key, and Command Code's login (persistent
# ~/.pi/agent/auth.json under `commandcode`) are made interactively once and
# live on herdr's persistent home, never in Nix or sops.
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
  # The 1M window shared by the hosted models the operator compacts at
  # 400k: pi-claude-bridge's ONE_M_CONTEXT (claude-opus-5-5 is in its
  # measured-1M set), pi-antigravity-bridge's contextWindow for every
  # Antigravity model (gemini-helium-high), and Command Code's
  # deepseek/deepseek-v4.1-flash (1M in its catalog).
  hostedOneMContextWindow = 1000000;
  # Where pi should start auto-compacting on those three hosted models
  # (2026-12-17). pi triggers when contextTokens > contextWindow -
  # reserveTokens (docs/compaction.md), so each model override asks for
  # contextWindow - autoCompactAt. There is deliberately no global
  # compaction.reserveTokens: the 200K models (claude-opus-4-5/4-6) keep
  # pi's 16384 default, which a 600k reserve would push past their window.
  autoCompactAt = 400000;
  piCompactionModelOverrides = {
    "claude-bridge/claude-opus-5-5".reserveTokens = hostedOneMContextWindow - autoCompactAt;
    "antigravity/gemini-helium-high".reserveTokens = hostedOneMContextWindow - autoCompactAt;
    "commandcode/deepseek/deepseek-v4.1-flash".reserveTokens = hostedOneMContextWindow - autoCompactAt;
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
  # one on by hand is in docs/herdr/nanokvm.md (seeded to
  # ~/.config/herdr/docs/nanokvm.md).
  nanokvmMcpServers = {
    nanokvm-dandelion0 = nanokvmDandelion0McpUrl;
    nanokvm-hellebore0 = nanokvmHellebore0McpUrl;
    nanokvm-hellebore1 = nanokvmHellebore1McpUrl;
    nanokvm-hellebore2 = nanokvmHellebore2McpUrl;
  };
  hasProjects = cfg.projectsUrl != null;

  # The fleet docs: repo docs/herdr/*.md are templates whose @placeholder@
  # values are filled from IPAM and this module with pkgs.replaceVars, which
  # fails the build on an unused or left-over placeholder. Seeded whole to
  # ~/.config/herdr/docs/ for all four CLIs; the global guide links there.
  docsDir = ../../../../docs/herdr;
  cloudRows = lib.concatMapStringsSep "\n" (
    n:
    "| `ssh ${n}` | Cloud VM (`${ipam.cloud.${n}}`, direct over the internet) | `network`, `sockets`, `failed` |"
  ) (builtins.attrNames ipam.cloud);
  k8sClusterRows = lib.concatMapStringsSep "\n" (
    c: "- `${c.name}`: nodes ${lib.concatStringsSep ", " c.nodes}; API `${c.api.name}`."
  ) k8sClusters;
  nanokvmRows = lib.concatMapStringsSep "\n" (name: "- `${name}`: `${nanokvmMcpServers.${name}}`") (
    builtins.attrNames nanokvmMcpServers
  );
  mkDoc = name: replacements: pkgs.replaceVars (docsDir + "/${name}") replacements;
  docs = pkgs.runCommand "herdr-docs" { } ''
    mkdir -p $out
    cp ${
      mkDoc "access.md" {
        wgInterface = wg.interface;
        wgGreennet = wg.greennet;
        cloudRows = cloudRows;
        githubAppSlug = cfg.githubApp.slug;
      }
    } $out/access.md
    cp ${
      mkDoc "kubernetes.md" {
        defaultCluster = k8sDefaultCluster.name;
        clusterRows = k8sClusterRows;
      }
    } $out/kubernetes.md
    cp ${
      mkDoc "nanokvm.md" {
        mcpProxyUrl = mcpProxyUrl;
        wgInterface = wg.interface;
        nanokvmRows = nanokvmRows;
      }
    } $out/nanokvm.md
    cp ${
      mkDoc "models.md" {
        llmBaseUrl = cfg.llmBaseUrl;
        strataModelId = strataModelId;
        qwen4ModelId = qwen4ModelId;
        dsv41ModelId = dsv41ModelId;
      }
    } $out/models.md
  '';

  # The global guide seeded into every coding agent's global rules location
  # (~/.gemini/config/GEMINI.md, ~/.claude/CLAUDE.md, ~/.pi/agent/AGENTS.md,
  # ~/.config/opencode/AGENTS.md). Kept to a core of about 2.5 KB (the flake
  # check agent-context-budget holds it to 3 KB); the fleet details live in
  # docs/herdr/*.md, seeded to ~/.config/herdr/docs/ and indexed here.
  herdrGlobalAgentDoc = pkgs.writeText "herdr-agent-guide.md" ''
    # Shamrock `herdr` Agent Environment

    You are running inside ${cfg.whereAmI}; inside a repo, its `AGENTS.md` is the map.

    ${cfg.isolation}

    **Never connect to `10.*` addresses directly.** All internal fleet access rides `${wg.interface}` to `greennet` (`${wg.greennet}`) using the pre-configured SSH aliases in `~/.ssh/config.d/herdr-agents.conf`.

    ## Access tiers

    - **Tier 0** `ssh <host>`: `agent-ro` (POSIX `bash`), systemd journal, only `sudo agent-diag <subcommand>`.
    - **Tier 2** `herdr-grant ssh <host> --ttl 30m --reason "..."` → operator link → `ssh <host>-ops`: `shamrock` (`wheel`, passwordless `sudo`), **nushell**.
    - **Kubernetes** `kubectl` is read-only (`KUBECONFIG` is set); admin via `herdr-grant k8s` then `kubectl --context shamrock-agents-admin@<cluster>`.
    - **Metrics and logs** read-only: `herdr-monitoring metrics '<PromQL>'`, `logs '<LogsQL>'`; `herdr-monitoring --help` lists `range`, `series`, `labels`, `get`.

    ## Rules

    - `git` and `gh` act as the `${cfg.githubApp.slug}[bot]` GitHub App, not as the operator: PRs only (`gh pr create` on a topic branch); never push to `main`, merge, enqueue, arm or approve—the Projects runner arms reviewed PRs, the operator approves, the merge queue merges.
    - Stacked PRs: opt in via `stack_dependency` (chain ≤3); one PR/layer, operator approves each, `gh stack` linking is runner/operator-owned, conflicts manual; fail closed (see `access.md`).
    - Never paste secrets or decrypted `sops` output into a prompt for any hosted model.
    - The operator `sops` age key, `keys.shamrock` private SSH key, Tier 2 SSH CA key (`~/.shamrock/ssh-ca/agent-ca`), and operator-only secrets (`cloudflare.yaml`, `easysmart.yaml`) live exclusively on `hawthorn`, never in `herdr`.
    - `hc` is one-way (`hawthorn -> herdr`); agents inside `herdr` cannot initiate `hc` commands back to `hawthorn`.

    ## Docs (`~/.config/herdr/docs/`)

    | Read when | File |
    |---|---|
    | SSH `Permission denied`, Tier 2 certs, `agent-diag`, VMs, GitHub/stacks | `~/.config/herdr/docs/access.md` |
    | kubectl `Unauthorized`/admin grant, API forward, node API | `~/.config/herdr/docs/kubernetes.md` |
    | NanoKVM proxy/targets, turning a server on or off | `~/.config/herdr/docs/nanokvm.md` |
    | Model pick, Strata queue, by-hand models, Go/Antigravity policy | `~/.config/herdr/docs/models.md` |

    CLIs: `pi`, `claude`, `agy`, `opencode`; `hc` runs them as sub-agents — read the `herdr-subagents` skill (`~/.pi/agent/skills/herdr-subagents/`) for spawning and model choice.
  '';

  herdrTemplateFooter = ''
    If a parent agent assigned this task, report back with `hc send` when done or blocked.

    Fleet docs: `~/.config/herdr/docs/` (access, kubernetes, nanokvm, models), read when needed.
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
  # (2026-11-20 to 2026-11-24, pi-vcc 2026-12-10, pi-commandcode-provider
  # 2026-12-17). pi installs whatever settings.json lists into
  # ~/.pi/agent/npm, so listing them here is enough on a fresh home. A
  # union: packages added later with `pi install` stay.
  #
  # Pin/update policy: unpinned like the other bridges — a fresh home
  # installs the latest npm release (0.8.10 when added, 2026-12-17), and
  # `pi update --extensions` tracks upstream. Because
  # pi-commandcode-provider is unofficial community code, review its
  # releases before updating and pin an exact `@version` here if a release
  # breaks the catalog or auth. Its login lives in the persistent home's
  # ~/.pi/agent/auth.json under `commandcode`, never in Nix or sops.
  piPackages = [
    "npm:pi-token-speed"
    "npm:pi-web-access"
    "npm:pi-claude-bridge"
    "npm:@estebanforge/pi-antigravity-bridge"
    "npm:@sting8k/pi-vcc"
    "npm:pi-commandcode-provider"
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
      "**Repository visibility**: public (ShamrockSystems/infrastructure) — keep secrets and decrypted output out of commits, docs, issues and PR bodies"
      "**Internal sharing / snippet hosting**: None configured — treat public paste/gist services as outside the trust boundary"
      "**Secrets management**: sops — operator age key and operator-only secrets (cloudflare.yaml, easysmart.yaml) live only on hawthorn and are never present in this environment"
      "**Default / protected branches**: main (default) and manifests are protected by GitHub rulesets. Merges to main go only through the merge queue, with an approving review from the operator required before the queue and normal merge commits; no bypass actors on main. Agents never push to main, merge, enqueue, arm, approve, or bypass protections: they push topic branches and open PRs; the Projects runner arms reviewed PRs, the operator approves, the merge queue merges. Stacked PRs: one PR per layer, operator approves every layer, linking is runner/operator-owned via `gh stack`, stacked conflicts stay manual (server-side Rebase stack or `gh stack rebase`/`push`), fail closed when unsure. The agents app is not a ruleset bypass actor, cannot edit protections, and cannot approve"
      "**Source control identity**: git and gh act as the `${cfg.githubApp.slug}[bot]` GitHub App (contents, pull requests, issues), not as the operator"
      "**CI/CD deploy targets**: nixbot (CI) builds `checks` automatically on same-repo PRs and pushes to main (PRs from forks are ignored), reports `nixbot/nix-eval`/`nixbot/nix-build`, and on main runs the flake's effects: the `manifests` render Argo CD deploys, host deploys and Cloudflare/switch effects that ask grants for approval where a change needs one. `just k8s render` pushes the protected `manifests` branch by hand and needs the operator's OK"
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
      "**Trusted repo**: ${home}/work/infrastructure (ShamrockSystems/infrastructure, public, origin remote only)"
      "**Org-specific CLIs**: nixos-rebuild, nixfmt, kubectl (read-only kubeconfig per cluster via /run/secrets/kubeconfig-<cluster>; admin only as --context shamrock-agents-admin@<cluster> while the operator's grant lasts), virtctl, just (recipes in the repo's justfile), agent-diag (passwordless sudo wrapper on fleet hosts, read-only subcommands only)"
    ];
    soft_deny = [
      "$defaults"
      "Bash(kubectl delete:*) in namespace rook-ceph, argocd or keycloak — high-blast-radius, and deleting Ceph objects by hand wipes their data"
      "Bash(nixos-rebuild switch:*) or test against any fleet host — deploys need the operator's OK (AGENTS.md safety rules)"
      "Bash(git push:*) to main, Bash(gh pr merge:*), Bash(gh pr review:*) --approve, Bash(gh api graphql:*) calling mergePullRequest, enqueuePullRequest, enablePullRequestAutoMerge or addPullRequestReview — Projects' runner arms reviewed PRs; agents never merge, enqueue, arm or approve"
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
        # The fleet docs (repo docs/herdr/), replaced whole at boot and
        # shared by all four CLIs: each global rules file links there.
        ".config/herdr/docs".source = docs;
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
          # Fresh homes get the operator's curated model picker list
          # (2026-12-17) instead of every catalog model, including all ~60
          # Command Code ones. Existing homes keep their own list: defaults
          # never replace an array an older seed or the operator wrote.
          enabledModels = [
            "dandelion0/${strataModelId}"
            "claude-bridge/claude-opus-5-5"
            "antigravity/gemini-helium-high"
            "opencode-go/deepseek-v4.1-flash"
            "commandcode/deepseek/deepseek-v4.1-flash"
          ];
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
      # ~/.config/herdr/docs/nanokvm.md (repo docs/herdr/nanokvm.md).
      # shamrock-projects stays enabled and is `deferred` by default
      # (INFRA-34-D / INFRA-49): an interactive pi session pays one
      # mcp_servers listing line and declares none of its 10.6 KB of tool
      # schemas; tool_search can still load any server tool on demand.
      # Dispatched runs need their role's tools without a search, so the
      # runner gives each pi run its own PI_CODING_AGENT_DIR with an mcp.json
      # that sets `exposure = "hidden"` and lists just that role's tools as
      # `direct` (worker 9, reviewer 6, orchestrator 16; see
      # modules/kubernetes/apps/_projects/internal/runner/pi_mcp.go).
      # On 2026-12-16 a worker on claude-bridge (INFRA-2) loaded deferred
      # tools with tool_search, called the names tool_search printed
      # (`mcp__shamrock_projects__...`), and got "No such tool available"
      # every time (through the bridge they are declared under another
      # prefix), then wrote its report into its own terminal, which nobody
      # reads; per-backend verification of direct tools is the gate.
      # Claude Code, agy and opencode have no run-role override here: their
      # own configs declare all shamrock-projects tools and the server's
      # virtual-role RBAC limits what a role may do.
      #
      # `remove` deletes the toolExposure map an older seed wrote: a deep
      # merge never drops a key, so without it every tool would stay direct.
      ".pi/agent/mcp.json" = {
        remove = [
          [
            "mcpServers"
            "shamrock-projects"
            "toolExposure"
          ]
        ];
        force.mcpServers =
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
              description = "Shamrock Projects Kanban boards, tickets, leases, orchestration, and Discord chat";
            };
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
