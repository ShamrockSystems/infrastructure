# Persistent coding-agent MicroVM on dandelion0, running herdr-core (`hc`) so
# remote agent sessions survive client laptops closing, sleeping, or powering
# off.
#
# Architecture:
#   - Client (`herdr-desktop` on hawthorn) connects over SSH to `herdr-core`
#     inside this MicroVM. The remote `herdr-core` owns all PTYs, spaces, tabs,
#     and agent lifecycles; `users.users.shamrock.linger = true` keeps it alive
#     with zero active SSH sessions.
#   - Isolation: runs under cloud-hypervisor on a host-internal NAT bridge
#     (`br-microvm`, 10.200.0.0/24). dandelion0's nftables forward filter allows
#     the VM to reach greennet DNS/NTP (10.200.0.10 -> 10.20.0.0), the
#     `wg-herdr` WireGuard overlay port on greennet, and the internet, while
#     rejecting all other RFC1918 traffic so agents cannot poke home devices,
#     BMCs, switches, or UPSes. dandelion0's input rules allow LiteLLM (:8080)
#     and explicitly reject direct SSH (:22) from `br-microvm`; all internal
#     agent SSH and NanoKVM MCP access rides `wg-herdr` and terminates on
#     greennet (`agent-ro`, `agent-jump`, `nanokvm-mcp-proxy`).
#   - Shared Nix store + hybrid storage: mounts host `/nix/store` read-only via
#     virtiofs so the VM does not duplicate packages on dandelion0's 108 GB root
#     SSD, paired with a 256 GiB sparse ext4 writable overlay on `/data/agents`
#     (`/nix/.rw-store`) so agents can run `nix develop` / `nix shell`. The
#     overlay is recreated empty every time the VM process starts (see the
#     volume definition for why). Agent
#     state and credentials (`/home/shamrock`) and SSH host keys live on the SSD
#     under `/var/lib/herdr-vm` for fast random I/O; larger repos live on
#     `/data/agents/work` mounted at `~/work`.
#   - Non-CUDA pkgs: dandelion0 sets `nixpkgs.config.cudaSupport = true`
#     globally for llama.cpp/Strata. Passing a separate non-CUDA pkgs instance
#     to the MicroVM avoids triggering CUDA rebuilds for ordinary CLI tools.
#   - Scoped secrets share: exposes ONLY `llm-api-key`, `ssh-agent-key`, the
#     `wg-herdr` WireGuard keys, and one admin kubeconfig per Kubernetes
#     cluster (`kubeconfig-<cluster>`) via a read-only virtiofs share
#     (`/run/secrets`) with per-file ownership matching guest UIDs (never
#     `/run/secrets/rendered`), and pre-seeds Pi's `~/.pi/agent/models.json`
#     and `~/.ssh/config.d/herdr-agents.conf`.
#   - Memory budget: Strata holds ~85 GiB of dandelion0's 125 GiB RAM. The VM
#     gets 12 GiB max with `balloon = true` (which enables virtio free-page
#     reporting on cloud-hypervisor so idle pages return to the host).
#   - Remote reachability: `herdr-lan` (ProxyJump dandelion0 -> 10.200.0.10),
#     from home or over WARP. The `herdr.shamrock.systems` Access hostname on
#     dandelion0's tunnel was removed on 2026-12-04, unused.
{
  inputs,
  ipam,
  keys,
  secrets,
  ...
}:
let
  mvm = ipam.microvm;
  vm = mvm.hosts.herdr;
  wg = ipam.agentOverlay;
  wgPeer = wg.peers.herdr;
  internetHosts = ipam.networks.shamrock-internet.statics;
  nutNodes = ipam.networks.shamrock-power.peers ++ ipam.networks.shamrock-power.members;
  # Kubernetes clusters the agents get an admin kubeconfig for, created on
  # hawthorn with `just k8s agent-kubeconfig <cluster>` into dandelion0's
  # sops file. Reached through an ssh forward via greennet's agent-jump
  # (agent-access.nix allows exactly these targets).
  k8sClusters = builtins.attrValues ipam.kubernetes.clusters;
  # Every forward binds the same 127.0.0.1:6443 (the kubeconfigs are minted
  # with that server), so only one cluster can be kubectl's default: the
  # first by name, held open by the `k8s-api-forward` user unit in the VM.
  k8sDefaultCluster = builtins.head k8sClusters;
  herdrStoreOverlayImage = "/data/agents/herdr-nix-store-overlay.img";
  # The "Shamrock Agents" GitHub App, which git and gh in herdr act as (see
  # `herdr-gh-token` in the guest). Created by the operator on 2026-12-04 and
  # installed on ShamrockSystems/infrastructure only, with contents, pull
  # requests and issues (write) and metadata (read). Deliberately without
  # checks, statuses, workflows or administration: agents must not be able
  # to report CI results, edit Actions workflows, or change repository
  # settings. Its private key is `herdr/github-app-key` in dandelion0's sops
  # file. None of these ids is secret.
  githubApp = {
    id = "6068588";
    installationId = "189245581";
    # The app's bot user, for the noreply address that links commits to it.
    botUserId = "365081080";
    slug = "shamrock-agents";
  };
in
{
  den.aspects.herdr-vm = {
    nixos =
      {
        config,
        pkgs,
        lib,
        ...
      }:
      let
        # Dedicated non-CUDA package set for the MicroVM, with `pkgs.unstable`
        # matching ~/nixos's overlay pattern so we get current herdr-core and
        # OSC-7501-capable coding agents without pulling CUDA into the guest.
        vmPkgs = import inputs.nixpkgs {
          system = "x86_64-linux";
          config.allowUnfree = true;
          overlays = [
            (final: _prev: {
              unstable = import inputs.nixpkgs-unstable {
                system = final.stdenv.hostPlatform.system;
                config.allowUnfree = true;
              };
            })
          ];
        };

        # The Strata model as LiteLLM names it (strata-server.nix).
        strataModelId = "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata";
        # Inkling-2-Mini isn't listed: it runs only by hand since Strata took
        # its P40 (llama-server.nix). Its client settings, when it was: a
        # reasoning_effort chat-template kwarg, with "none" for thinking off
        # (its template defaults to high), 64K context (d8dadb3).

        piModelsJson = pkgs.writeText "pi-models.json" (
          let
            # Both Strata (serve/frontend.py) and llama-server natively parse
            # `chat_template_kwargs` (`enable_thinking`, `reasoning_effort`),
            # and LiteLLM passes `chat_template_kwargs` through unchanged.
            # Using `chat-template` mode ensures thinking=off sends an explicit
            # `enable_thinking: false` instead of omitting the parameter (which
            # would make Strata fall back to its template default of `xhigh`).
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
          builtins.toJSON {
            "$schema" = "https://pi.dev/schemas/models.schema.json";
            providers.dandelion0 = {
              name = "dandelion0 LiteLLM";
              baseUrl = "http://${mvm.gateway}:8080/v1";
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
                  contextWindow = 524288;
                  maxTokens = 32768;
                  compat = qwenCompat;
                }
                {
                  id = "Qwen3.5-9B-UD-Q4_K_XL";
                  name = "Qwen3.5 9B (P4000)";
                  reasoning = true;
                  contextWindow = 98304;
                  maxTokens = 16384;
                  compat = qwenCompat;
                }
              ];
            };
          }
        );

        piSettingsJson = pkgs.writeText "pi-settings.json" (
          builtins.toJSON {
            defaultProvider = "dandelion0";
            defaultModel = strataModelId;
          }
        );

        opencodeJson = pkgs.writeText "opencode.json" (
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
          builtins.toJSON {
            "$schema" = "https://opencode.ai/config.json";
            providers.dandelion0 = {
              name = "dandelion0 LiteLLM";
              package = "@ai-sdk/openai-compatible";
              settings = {
                baseURL = "http://${mvm.gateway}:8080/v1";
                # Resolved at runtime from the read-only host secret share so
                # the key never enters the Nix store or ~/.config/opencode/opencode.json.
                apiKey = "{file:/run/secrets/llm-api-key}";
              };
              models = {
                ${strataModelId} = {
                  name = "Qwen3.8 Flash Next (Strata 3xP40)";
                  limit = {
                    context = 524288;
                    output = 32768;
                  };
                  capabilities = reasoningCaps;
                };
                "Qwen3.5-9B-UD-Q4_K_XL" = {
                  name = "Qwen3.5 9B (P4000)";
                  limit = {
                    context = 98304;
                    output = 16384;
                  };
                  capabilities = reasoningCaps;
                };
              };
            };
            model = "dandelion0/${strataModelId}";
          }
        );

        mcpProxyUrl = "http://${wg.greennet}:${toString wg.mcpProxyPort}";
        nanokvmDandelion0McpUrl = "${mcpProxyUrl}/dandelion0/mcp";
        nanokvmHellebore0McpUrl = "${mcpProxyUrl}/hellebore0/mcp";
        nanokvmHellebore1McpUrl = "${mcpProxyUrl}/hellebore1/mcp";
        nanokvmHellebore2McpUrl = "${mcpProxyUrl}/hellebore2/mcp";

        # MCP servers registered in agy, claude, and opencode on every boot,
        # one per nanokvm-mcp-proxy target. Passed to jq as JSON, so adding a
        # KVM here is the only change the seed script needs.
        nanokvmMcpServers = builtins.toJSON {
          nanokvm-dandelion0 = nanokvmDandelion0McpUrl;
          nanokvm-hellebore0 = nanokvmHellebore0McpUrl;
          nanokvm-hellebore1 = nanokvmHellebore1McpUrl;
          nanokvm-hellebore2 = nanokvmHellebore2McpUrl;
        };

        # Global environment and fleet access guide seeded into every coding
        # agent's global rules location (~/.gemini/config/GEMINI.md,
        # ~/.claude/CLAUDE.md, ~/.pi/agent/AGENTS.md,
        # ~/.config/opencode/AGENTS.md) so agents started in any directory
        # know how to use the wg-herdr SSH aliases, agent-diag, Tier 2 certs,
        # NanoKVM MCP proxy, and local LiteLLM gateway.
        herdrGlobalAgentDoc = pkgs.writeText "herdr-agent-guide.md" ''
          # Shamrock `herdr` Agent Environment & Fleet Access Guide

          You are running inside the `herdr` persistent coding-agent MicroVM on
          `dandelion0` (`10.200.0.10` on `br-microvm`, `${wgPeer.ipAddress}` on
          `${wg.interface}`). The infrastructure flake checkout lives at
          `/home/shamrock/work/infrastructure` (read its `AGENTS.md` when doing
          infrastructure work).

          ## 1. Network Isolation & `wg-herdr` Choke Point

          - Direct RFC1918 traffic (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`)
            from `herdr` is rejected by `dandelion0`'s firewall, and `greennet`
            drops all L3 forwarding off `${wg.interface}`.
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

          - `agent-ro`'s login shell is **POSIX `bash`**.
          - `agent-ro` is in `systemd-journal`, so `journalctl -u <unit> -n 100 --no-pager`
            and `systemctl status <unit>` work directly without `sudo`.
          - `sudo agent-diag <subcommand>` is an immutable Nix-store wrapper and
            the only passwordless `sudo` command available to `agent-ro`.

          ## 3. Tier 2 — Time-Bounded Elevated SSH (`<host>-ops`, `shamrock` / `wheel`, `nushell`)

          - Aliases: `ssh greennet-ops`, `ssh dandelion0-ops`,
            `ssh hellebore0-ops`, `ssh hellebore1-ops`, `ssh hellebore2-ops`,
            `ssh nut-office-ops`, `ssh nut-rack-2200-ops`, `ssh nut-rack-1500-ops`.
          - These use short-lived, single-host SSH certificates at
            `~/.ssh/certs/<host>-cert.pub`. They fail with `Permission denied`
            until the operator mints a grant from `hawthorn`:
            `just agent-grant <host> [ttl=30m]` (revoked early with
            `just agent-revoke <host>`).
          - `<host>-ops` logs in as `shamrock` (`wheel`, passwordless `sudo`).
            **Important:** `shamrock`'s login shell is **nushell** (`ls` prints
            a table, not paths; wrap POSIX shell pipelines in `bash -c '...'`).

          ## 4. NanoKVM MCP Reverse Proxy (`${mcpProxyUrl}`)

          - Health & target discovery: `curl -s ${mcpProxyUrl}/healthz`
          - `dandelion0` NanoKVM Full Streamable HTTP MCP endpoint:
            `${nanokvmDandelion0McpUrl}`
            - Pre-registered as MCP server `nanokvm-dandelion0` in `agy`
              (`~/.gemini/config/mcp_config.json`), `claude`
              (`~/.claude.json`), `opencode`
              (`~/.config/opencode/opencode.json`), and `pi`
              (`~/.pi/agent/mcp.json`, `deferred`: find the tools with
              `tool_search`).
            - `greennet` injects the upstream Bearer API key from `sops` and
              logs every tool call to `journald`.
            - Tools: `cube_screenshot`, `cube_click_mouse`, `cube_move_mouse`,
              `cube_press_keys`, `cube_scroll_mouse`, `cube_type_text`.
          - `hellebore0` NanoKVM PCIe Streamable HTTP MCP endpoint:
            `${nanokvmHellebore0McpUrl}`
            - Pre-registered as MCP server `nanokvm-hellebore0` in `agy`,
              `claude`, `opencode`, and `pi`, with the same tools, key injection and
              logging.
          - `hellebore1` NanoKVM PCIe Streamable HTTP MCP endpoint:
            `${nanokvmHellebore1McpUrl}`
            - Pre-registered as MCP server `nanokvm-hellebore1` in `agy`,
              `claude`, `opencode`, and `pi`, with the same tools, key injection and
              logging.
          - `hellebore2` NanoKVM PCIe Streamable HTTP MCP endpoint:
            `${nanokvmHellebore2McpUrl}`
            - Pre-registered as MCP server `nanokvm-hellebore2` in `agy`,
              `claude`, `opencode`, and `pi`, with the same tools, key injection and
              logging.

          ## 5. Local LLM Gateway (`dandelion0` LiteLLM)

          - OpenAI-compatible base URL: `http://${mvm.gateway}:8080/v1`
          - API key file: `/run/secrets/llm-api-key`
          - Models: `Qwen3.8-Flash-Next-UD-IQ4_XS-Strata` (3× Tesla P40,
            512K; one request at a time, so parallel agents queue) and
            `Qwen3.5-9B-UD-Q4_K_XL` (Quadro P4000). `Inkling-2-Mini-UD-Q4_K_XL`
            runs only when the operator starts it, which stops Strata.

          ## 6. Coding Agents & Hosted Models

          - CLIs: `pi`, `claude`, `agy` (Antigravity, the Gemini CLI) and
            `opencode`. `hc` runs any of them as a sub-agent: read the
            `herdr-subagents` skill (`~/.pi/agent/skills/herdr-subagents/`)
            for spawning, model choice and benchmark results.
          - pi providers (`pi --list-models`): `dandelion0` (the local
            models above), `claude-bridge` (Claude through Claude Code's
            login, on the operator's Claude Pro quota), `antigravity` (agy's
            Google login) and `opencode-go` (the OpenCode Go subscription:
            Kimi, DeepSeek, GLM, Qwen, MiniMax, Gemini 4 Argon and others).
            The bridges are pi packages the operator installed with
            `pi install`, not managed by this flake.
          - Free models: use only `opencode-go/*-free`. Don't use OpenCode
            Zen's `opencode/*-free` models (one small shared quota, and several
            train on request data). Keep Go's "allow endpoints that train on
            request data" setting off.
          - Gemini via Antigravity is limited to Hydrogen and 3.8 Flash until
            the operator's bundled Google AI Pro trial becomes paid (around
            May 2027). Gemini 4 Argon is available now as
            `opencode-go/gemini-4-argon`.
          - Never paste secrets or decrypted `sops` output into a prompt for
            any hosted model.
          - Changes to the operator's repositories go through pull requests:
            push a topic branch and open a PR (`gh pr create`); never push
            to `main`, merge, or approve. The operator reviews and merges.
          - `git` and `gh` act as the `${githubApp.slug}[bot]` GitHub App,
            not as the operator: `herdr-gh-token` mints a one-hour
            installation token from `/run/secrets/github-app-key` and caches
            it. The app is installed on `ShamrockSystems/infrastructure` only,
            with contents, pull requests and issues; it cannot touch
            workflows, checks or settings, and `gh` commands that need a
            user (`gh api user`, `gh auth status` details) do not apply.

          ## 7. Kubernetes (admin kubeconfig per cluster)

          - `KUBECONFIG` lists `/run/secrets/kubeconfig-<cluster>` (identity
            `shamrock-agents`, group `shamrock:agents`, bound to
            `cluster-admin` by RBAC). Each points at `https://127.0.0.1:6443`.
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
          - Admin access is for bootstrapping; it may be replaced by
            grant-based access once an IdP is set up.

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
          - Tier 2 elevated SSH (`shamrock` / nushell, after operator runs `just agent-grant <host>` on hawthorn):
            `ssh <host>-ops`
          - NanoKVM MCP servers (`${mcpProxyUrl}/healthz`): `nanokvm-dandelion0` `${nanokvmDandelion0McpUrl}` | `nanokvm-hellebore0` `${nanokvmHellebore0McpUrl}` | `nanokvm-hellebore1` `${nanokvmHellebore1McpUrl}` | `nanokvm-hellebore2` `${nanokvmHellebore2McpUrl}`
          - Local LiteLLM gateway: `http://${mvm.gateway}:8080/v1` (key at `/run/secrets/llm-api-key`)
          - Kubernetes: `kubectl` just works (`KUBECONFIG` is set; the `k8s-api-forward` user unit holds the API forward)
        '';

        herdrTemplateClaude = pkgs.writeText "claude.md" ''
          ---
          description: Claude Code interactive coding agent
          command: claude
          ---
          You are running inside a persistent Herdr terminal on dandelion0.
          ${herdrTemplateFooter}
        '';

        herdrTemplateAgy = pkgs.writeText "agy.md" ''
          ---
          description: Antigravity CLI interactive coding agent
          command: agy
          ready: quiet
          ---
          You are running inside a persistent Herdr terminal on dandelion0.
          ${herdrTemplateFooter}
        '';

        # The model and thinking level are pinned here rather than taken from
        # ~/.pi/agent/settings.json, which is seeded once and user-editable.
        # Thinking low: on 2026-11-24 four pi agents (off/low/medium/high)
        # did the same rackviz feature task and all passed the hidden tests;
        # low used the fewest output tokens (8.6k vs 10.7-11.4k) and tool
        # calls (23 vs 25-32). Off made up for it with more tool round-trips,
        # and high once spent 23k reasoning tokens (394 s) on a question that
        # medium answered in 2.3k. Strata serves one request at a time, so
        # tokens are wall time.
        herdrTemplatePi = pkgs.writeText "pi.md" ''
          ---
          description: Pi coding agent backed by dandelion0 Qwen3.8-Flash-Next (Strata), thinking low
          command: pi --model dandelion0/${strataModelId} --thinking low
          ---
          You are running inside a persistent Herdr terminal on dandelion0 using the local Qwen3.8-Flash-Next model.
          ${herdrTemplateFooter}
        '';

        herdrTemplateOpencode = pkgs.writeText "opencode.md" ''
          ---
          description: OpenCode coding agent backed by dandelion0 Qwen3.8-Flash-Next (Strata)
          command: opencode --standalone
          ---
          You are running inside a persistent Herdr terminal on dandelion0 using the local Qwen3.8-Flash-Next model.
          ${herdrTemplateFooter}
        '';

        # Managed SSH client aliases for the fleet, included from ~/.ssh/config.
        # Plain hostnames (`greennet`, `dandelion0`, `hellebore*`, `nut-*`) use
        # Tier 0 read-only `agent-ro`; `<host>-ops` aliases use Tier 2
        # short-lived SSH CA certificates pushed by `just agent-grant <host> [ttl]`.
        jumpTargets = internetHosts ++ nutNodes;

        mkJumpTargetConf = t: ''
          Host ${t.hostname}
            HostName ${t.ipAddress}
            User agent-ro
            ProxyJump agent-jump-greennet
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          Host ${t.hostname}-ops
            HostName ${t.ipAddress}
            User shamrock
            ProxyJump agent-jump-greennet
            IdentityFile /run/secrets/ssh-agent-key
            CertificateFile ~/.ssh/certs/${t.hostname}-cert.pub
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new
        '';

        mkK8sForward = name: target: ''
          Host ${name}
            HostName ${wg.greennet}
            User agent-jump
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new
            SessionType none
            ExitOnForwardFailure yes
            LocalForward 127.0.0.1:6443 ${target}
        '';
        mkK8sForwardConf =
          c:
          lib.concatStringsSep "\n" (
            [ (mkK8sForward "k8s-${c.name}" "${c.api.clusterIp}:443") ]
            ++ map (
              n:
              mkK8sForward "k8s-${c.name}-${n}" "${
                (ipam.staticByName ipam.networks.${c.networks.service} n).ipAddress
              }:${toString c.api.port}"
            ) c.nodes
          );

        herdrSshAgentsConf = pkgs.writeText "herdr-agents.conf" ''
          # Managed by herdr-vm.nix -- overwritten on VM boot.
          # Put custom SSH entries in ~/.ssh/config outside this include.

          Host agent-jump-greennet
            HostName ${wg.greennet}
            User agent-jump
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          Host greennet
            HostName ${wg.greennet}
            User agent-ro
            IdentityFile /run/secrets/ssh-agent-key
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          Host greennet-ops
            HostName ${wg.greennet}
            User shamrock
            IdentityFile /run/secrets/ssh-agent-key
            CertificateFile ~/.ssh/certs/greennet-cert.pub
            IdentitiesOnly yes
            StrictHostKeyChecking accept-new

          ${lib.concatMapStringsSep "\n" mkJumpTargetConf jumpTargets}

          # Kubernetes API forwards: `ssh -f k8s-<cluster>` holds
          # 127.0.0.1:<port> open to the cluster's API (its announced
          # ClusterIP); `k8s-<cluster>-<node>` goes to one node's API server
          # directly, for before Cilium announces the ClusterIP.
          ${lib.concatMapStringsSep "\n" mkK8sForwardConf k8sClusters}
        '';
      in
      {
        imports = [
          inputs.microvm.nixosModules.host
          {
            sops.secrets = builtins.listToAttrs (
              map (c: {
                name = "herdr/kubeconfig-${c.name}";
                value = {
                  sopsFile = secrets + "/hosts/dandelion0.yaml";
                  restartUnits = [ "herdr-vm-secrets.service" ];
                };
              }) k8sClusters
            );
          }
        ];

        # ── Host bridge, NAT, and isolation firewall ──────────────────────
        #
        # Separate host-local bridge rather than bridging dandelion0's physical
        # NIC: zero risk to 10-uplink during live switches, and nftables can
        # cleanly isolate the VM from every internal Shamrock/home subnet.
        systemd.network = {
          netdevs."20-br-microvm" = {
            netdevConfig = {
              Kind = "bridge";
              Name = mvm.bridge;
            };
          };
          networks."20-br-microvm" = {
            matchConfig.Name = mvm.bridge;
            address = [ "${mvm.gateway}/24" ];
            networkConfig.ConfigureWithoutCarrier = true;
          };
          networks."21-microvm-taps" = {
            matchConfig.Name = "vm-*";
            networkConfig.Bridge = mvm.bridge;
          };
        };

        boot.kernel.sysctl."net.ipv4.ip_forward" = 1;

        networking.nftables = {
          enable = true;
          tables.microvm-nat = {
            family = "ip";
            content = ''
              chain postrouting {
                type nat hook postrouting priority srcnat; policy accept;
                iifname "${mvm.bridge}" oifname != "${mvm.bridge}" masquerade
              }
            '';
          };
          tables.microvm-input = {
            family = "inet";
            content = ''
              chain input {
                type filter hook input priority filter; policy accept;
                # base.nix enables services.openssh.openFirewall globally
                # (TCP 22 on every interface). Explicitly reject SSH arriving
                # from the MicroVM bridge so herdr reaches dandelion0 only
                # through greennet's audited bastion over wg-herdr.
                iifname "${mvm.bridge}" tcp dport 22 reject
              }
            '';
          };
        };

        networking.firewall = {
          # Drop forwarded traffic by default so only explicitly permitted VM
          # egress leaves dandelion0.
          filterForward = true;
          interfaces.${mvm.bridge}.allowedTCPPorts = [ 8080 ];
          extraForwardRules = ''
            # Allow greennet DNS, NTP, and the wg-herdr WireGuard overlay;
            # reject every other RFC1918 destination so autonomous agents
            # cannot reach home, mgmt, oob, power, swmgmt, or Arista VLANs
            # directly without passing through greennet's policy choke point.
            iifname "${mvm.bridge}" ip daddr ${ipam.transit.greennet} tcp dport 53 accept
            iifname "${mvm.bridge}" ip daddr ${ipam.transit.greennet} udp dport { 53, 123, ${toString wg.listenPort} } accept
            iifname "${mvm.bridge}" ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 } reject
            iifname "${mvm.bridge}" accept
            oifname "${mvm.bridge}" ct state { established, related } accept
          '';
        };

        # ── Scoped host secret share for herdr ────────────────────────────
        #
        # Only explicitly enumerated secrets are materialized into
        # `/run/herdr-vm-secrets`, never `/run/secrets/rendered` (which also
        # holds cloudflared-ssh.env). Copied as regular files rather than
        # symlinks because virtiofsd's sandbox cannot follow symlinks outside
        # the shared directory.
        #
        # Directory mode is 0755 root:root so systemd-network (UID/GID 152 on
        # both dandelion0 and herdr) can traverse into it; per-file modes lock
        # each secret strictly to its consumer:
        #   - llm-api-key:            0440 root:users  (shamrock / Pi)
        #   - ssh-agent-key:          0400 1000:100    (OpenSSH requires 0400/0600)
        #   - wg-herdr-{private,preshared}-key: 0400 152:152 (systemd-network)
        #   - github-app-key:         0400 1000:100    (herdr-gh-token)
        systemd.services.herdr-vm-secrets = {
          description = "Materialize scoped secrets for the herdr MicroVM";
          before = [ "microvm-virtiofsd@herdr.service" ];
          wantedBy = [ "microvm-virtiofsd@herdr.service" ];
          serviceConfig = {
            Type = "oneshot";
            RemainAfterExit = true;
          };
          script = ''
            install -d -m 0755 -o root -g root /run/herdr-vm-secrets
            install -m 0440 -o root -g users \
              ${config.sops.secrets."llama-server/api-key".path} \
              /run/herdr-vm-secrets/llm-api-key
            install -m 0400 -o 1000 -g 100 \
              ${config.sops.secrets."herdr/ssh-agent-key".path} \
              /run/herdr-vm-secrets/ssh-agent-key
            install -m 0400 -o 152 -g 152 \
              ${config.sops.secrets."wireguard/herdr/private-key".path} \
              /run/herdr-vm-secrets/wg-herdr-private-key
            install -m 0400 -o 152 -g 152 \
              ${config.sops.secrets."wireguard/herdr/preshared-key".path} \
              /run/herdr-vm-secrets/wg-herdr-preshared-key
            install -m 0400 -o 1000 -g 100 \
              ${config.sops.secrets."herdr/github-app-key".path} \
              /run/herdr-vm-secrets/github-app-key
            ${lib.concatMapStringsSep "\n" (c: ''
              install -m 0400 -o 1000 -g 100 \
                ${config.sops.secrets."herdr/kubeconfig-${c.name}".path} \
                /run/herdr-vm-secrets/kubeconfig-${c.name}
            '') k8sClusters}
          '';
        };

        sops.secrets."llama-server/api-key".restartUnits = [ "herdr-vm-secrets.service" ];
        sops.secrets."herdr/ssh-agent-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."wireguard/herdr/private-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."wireguard/herdr/preshared-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };
        sops.secrets."herdr/github-app-key" = {
          sopsFile = secrets + "/hosts/dandelion0.yaml";
          restartUnits = [ "herdr-vm-secrets.service" ];
        };

        # Hybrid storage layout:
        #   SSD: /var/lib/herdr-vm/{home,ssh} (under root-owned /var/lib so
        #        systemd-tmpfiles sees no unsafe ownership transitions)
        #   HDD: /data/agents/work (1.4 TiB free for repos) + sparse nix overlay
        #        (recreated on every VM start; see `microvm@herdr` below)
        # /data/agents stays owned by shamrock (same owner as /data, avoiding
        # an unsafe tmpfiles transition) with group `kvm` and mode 0775 so the
        # `microvm` user can create and open the writable Nix store image there.
        systemd.tmpfiles.rules = [
          "d /run/herdr-vm-secrets 0755 root root -"
          "d /var/lib/herdr-vm 0755 root root -"
          "d /var/lib/herdr-vm/ssh 0700 root root -"
          "d /var/lib/herdr-vm/home 0700 1000 100 -"
          "d /data/agents 0775 shamrock kvm -"
          "d /data/agents/work 0755 1000 100 -"
        ];

        # /data is mounted `nofail`; wait for it before launching virtiofsd or
        # the VM so the work share and writable Nix store volume are present.
        systemd.services."microvm-virtiofsd@herdr" = {
          after = [ "herdr-vm-secrets.service" ];
          wants = [ "herdr-vm-secrets.service" ];
          unitConfig.RequiresMountsFor = [ "/data" ];
        };
        #
        # Delete the writable Nix store overlay image before each VM start, so
        # microvm-run's createVolumesScript makes a fresh sparse one at the
        # configured size. Nothing useful is lost: the guest's root (and with
        # it /nix/var/nix/db) is tmpfs, so after a restart every path in the
        # upper layer is unregistered and Nix will never reuse it. It deletes
        # and rebuilds/re-substitutes instead. Before this reset, the old 16 GiB
        # image filled with those orphans (2026-11-21: 15 GiB, 18k paths, every
        # sampled one invalid), which no in-guest GC could see.
        # The reset only runs when the cloud-hypervisor process starts (host
        # boot, a deploy that changes the VM, `systemctl restart microvm@herdr`).
        # A reboot from inside the guest that the hypervisor handles in-process
        # skips it.
        systemd.services."microvm@herdr" = {
          unitConfig.RequiresMountsFor = [ "/data" ];
          serviceConfig.ExecStartPre = [
            "${pkgs.coreutils}/bin/rm -f ${herdrStoreOverlayImage}"
          ];
        };

        microvm.autostart = [ "herdr" ];

        # ── Declarative MicroVM guest definition ──────────────────────────
        microvm.vms.herdr = {
          pkgs = vmPkgs;
          config =
            { pkgs, ... }:
            let
              # ── GitHub App identity ──────────────────────────────────
              #
              # Prints an installation token for the Shamrock Agents app
              # (githubApp above), minted with gh-token from the private key
              # on the secrets share. Installation tokens last an hour; one
              # is cached per user in the runtime dir (tmpfs, 0700) and
              # replaced once it has under 15 minutes left, so a long push or
              # `gh` session never starts on a token about to expire. flock
              # keeps parallel agents from minting one each.
              #
              # Replaced the operator's own `gh auth login` (a PAT with repo,
              # workflow, gist and read:org scopes) on 2026-12-04: agents now
              # act as the app, scoped to the repositories it is installed on.
              herdrGhToken = pkgs.writeShellApplication {
                name = "herdr-gh-token";
                runtimeInputs = [
                  pkgs.gh-token
                  pkgs.jq
                  pkgs.util-linux
                  pkgs.coreutils
                ];
                text = ''
                  key=/run/secrets/github-app-key
                  if [ ! -r "$key" ]; then
                    echo "herdr-gh-token: $key is not readable" >&2
                    exit 1
                  fi
                  dir="''${XDG_RUNTIME_DIR:-/tmp/herdr-gh-token-$(id -u)}"
                  [ -d "$dir" ] || mkdir -m 0700 "$dir"
                  cache="$dir/herdr-gh-token.json"
                  exec 9>"$cache.lock"
                  flock 9
                  if [ -s "$cache" ] \
                    && jq -e --argjson now "$(date +%s)" \
                      '(.expires_at | fromdateiso8601) - $now > 900' "$cache" >/dev/null 2>&1; then
                    jq -r .token "$cache"
                    exit 0
                  fi
                  umask 077
                  gh-token generate \
                    --app-id ${githubApp.id} \
                    --installation-id ${githubApp.installationId} \
                    --key "$key" > "$cache.new"
                  mv "$cache.new" "$cache"
                  jq -r .token "$cache"
                '';
              };
              # git's credential helper protocol: answer `get` with the app
              # token (an installation token authenticates as user
              # x-access-token), ignore `store` and `erase`.
              herdrGitCredential = pkgs.writeShellApplication {
                name = "herdr-git-credential";
                text = ''
                  [ "''${1:-}" = get ] || exit 0
                  cat >/dev/null
                  # Assigned first, so a failed mint fails the helper (errexit)
                  # instead of answering with an empty password.
                  token="$(${herdrGhToken}/bin/herdr-gh-token)"
                  printf 'username=x-access-token\npassword=%s\n' "$token"
                '';
              };
              # gh with the app token in GH_TOKEN, which gh prefers over any
              # stored login. No fallback to a stored login: if the token
              # can't be minted, gh fails rather than quietly acting as
              # someone else. An explicit GH_TOKEN is left alone.
              herdrGh = pkgs.writeShellScriptBin "gh" ''
                if [ -z "''${GH_TOKEN:-}" ]; then
                  GH_TOKEN="$(${herdrGhToken}/bin/herdr-gh-token)" || exit 1
                  export GH_TOKEN
                fi
                exec ${pkgs.gh}/bin/gh "$@"
              '';
            in
            {
              system.stateVersion = "26.05";

              networking = {
                hostName = "herdr";
                useNetworkd = true;
                useDHCP = false;
                timeServers = [ ipam.transit.greennet ];
                firewall.allowedTCPPorts = [ 22 ];
              };

              systemd.network.networks."10-eth" = {
                matchConfig.MACAddress = vm.mac;
                address = [ "${vm.ipAddress}/24" ];
                gateway = [ mvm.gateway ];
                dns = [ ipam.transit.greennet ];
                linkConfig.RequiredForOnline = "routable";
              };

              # Point-to-point WireGuard overlay to greennet. Declared as plain
              # networkd units (same pattern as slzb-mr3u / nut-node) so a
              # missing secret never prevents eth0 from coming up.
              systemd.network.netdevs."40-${wg.interface}" = {
                netdevConfig = {
                  Name = wg.interface;
                  Kind = "wireguard";
                };
                wireguardConfig = {
                  PrivateKeyFile = "/run/secrets/wg-herdr-private-key";
                  RouteTable = "main";
                };
                wireguardPeers = [
                  {
                    PublicKey = wg.greennetPublicKey;
                    PresharedKeyFile = "/run/secrets/wg-herdr-preshared-key";
                    Endpoint = "${ipam.transit.greennet}:${toString wg.listenPort}";
                    AllowedIPs = [ "${wg.greennet}/32" ];
                    PersistentKeepalive = 25;
                  }
                ];
              };

              systemd.network.networks."40-${wg.interface}" = {
                matchConfig.Name = wg.interface;
                address = [ "${wgPeer.ipAddress}/32" ];
                linkConfig.RequiredForOnline = "no";
              };

              # Ensure /run/secrets is mounted before networkd reads the
              # WireGuard key files.
              systemd.services.systemd-networkd = {
                after = [ "run-secrets.mount" ];
                wants = [ "run-secrets.mount" ];
              };

              time.timeZone = "America/New_York";
              i18n.defaultLocale = "en_US.UTF-8";

              # ── MicroVM hardware, shares, and writable store overlay ────
              microvm = {
                hypervisor = "cloud-hypervisor";
                vcpu = 6;
                mem = 12288;
                # Enables virtio free-page reporting on cloud-hypervisor so
                # unused guest pages return to dandelion0 (Strata headroom).
                balloon = true;
                # Lets cloud-hypervisor deliver systemd-notify readiness over vsock.
                vsock.cid = 3;

                interfaces = [
                  {
                    type = "tap";
                    id = "vm-herdr";
                    mac = vm.mac;
                  }
                ];

                shares = [
                  {
                    tag = "ro-store";
                    source = "/nix/store";
                    mountPoint = "/nix/.ro-store";
                    proto = "virtiofs";
                  }
                  {
                    tag = "persist-home";
                    source = "/var/lib/herdr-vm/home";
                    mountPoint = "/home/shamrock";
                    proto = "virtiofs";
                  }
                  {
                    tag = "persist-ssh";
                    source = "/var/lib/herdr-vm/ssh";
                    mountPoint = "/var/lib/ssh-host-keys";
                    proto = "virtiofs";
                  }
                  {
                    tag = "work";
                    source = "/data/agents/work";
                    mountPoint = "/home/shamrock/work";
                    proto = "virtiofs";
                  }
                  {
                    tag = "llm-secrets";
                    source = "/run/herdr-vm-secrets";
                    mountPoint = "/run/secrets";
                    proto = "virtiofs";
                    readOnly = true;
                  }
                ];

                # Overlay /nix/store with a sparse 256 GiB ext4 image on /data
                # (HDD) so agents can run `nix develop` / `nix shell` /
                # `nix flake check` without touching dandelion0's host store or
                # filling the SSD. Sparse, so it only costs what is written; the
                # host recreates it empty on every VM start (see the
                # `microvm@herdr` ExecStartPre above).
                #
                # Don't run `nix-collect-garbage` in the guest. Host store paths
                # seen through the lower layer aren't in the guest's database,
                # so GC "deletes" them by writing whiteouts that hide them. If
                # the overlay fills up between restarts, restart the VM.
                #
                # A virtiofs directory as the upper layer ("unbounded") was
                # rejected: overlayfs needs trusted xattrs and other features
                # that virtiofs doesn't reliably provide for an upper dir.
                writableStoreOverlay = "/nix/.rw-store";
                volumes = [
                  {
                    image = herdrStoreOverlayImage;
                    mountPoint = "/nix/.rw-store";
                    size = 262144;
                    fsType = "ext4";
                    autoCreate = true;
                  }
                ];
              };

              # Mount order: /home/shamrock/work sits inside /home/shamrock.
              fileSystems."/home/shamrock".neededForBoot = false;
              fileSystems."/home/shamrock/work".depends = [ "/home/shamrock" ];
              fileSystems."/var/lib/ssh-host-keys".neededForBoot = true;
              fileSystems."/run/secrets".neededForBoot = true;

              # ── SSH, user, and lingering ────────────────────────────────
              #
              # Host key lives on the persistent share so VM rebuilds never
              # trigger SSH host-key-changed warnings.
              services.openssh = {
                enable = true;
                settings = {
                  PasswordAuthentication = false;
                  KbdInteractiveAuthentication = false;
                };
                hostKeys = [
                  {
                    path = "/var/lib/ssh-host-keys/ssh_host_ed25519_key";
                    type = "ed25519";
                  }
                ];
              };

              # POSIX bash login shell: herdr-core's SSH transport invokes
              # `sh -c '...'` expecting zero stdout/stderr noise on login, and
              # coding agents expect POSIX sh/bash for tool execution.
              # `linger = true` keeps `herdr-core` and all agent PTYs alive
              # after SSH disconnects and laptop sleep/shutdown.
              users.users.shamrock = {
                uid = 1000;
                isNormalUser = true;
                group = "users";
                extraGroups = [ "wheel" ];
                linger = true;
                openssh.authorizedKeys.keys = [ keys.shamrock ];
              };

              security.sudo.wheelNeedsPassword = false;

              # ── Kubernetes API forward ──────────────────────────────────
              #
              # kubectl's default kubeconfig talks to 127.0.0.1:6443, which is
              # only open while an `ssh k8s-<cluster>` forward runs. Holding
              # it from a lingering user unit makes kubectl work with no
              # setup, and lets agents stop it without sudo when they need
              # the port for a per-node forward (`k8s-<cluster>-<node>`).
              # It reads the managed alias file from the store rather than
              # ~/.ssh/config, so it does not race herdr-seed-config at boot.
              # Keepalives notice a dead path (greennet reboot, wg-herdr
              # rekey) within ~45 s; Restart reconnects, never giving up, and
              # ExitOnForwardFailure makes it retry while a manual forward
              # holds the port.
              systemd.user.services.k8s-api-forward = {
                description = "Kubernetes API forward to ${k8sDefaultCluster.name} on 127.0.0.1:6443";
                wantedBy = [ "default.target" ];
                unitConfig.StartLimitIntervalSec = 0;
                serviceConfig = {
                  ExecStart = lib.escapeShellArgs [
                    "${pkgs.openssh}/bin/ssh"
                    "-F"
                    "${herdrSshAgentsConf}"
                    "-N"
                    "-o"
                    "BatchMode=yes"
                    "-o"
                    "ServerAliveInterval=15"
                    "-o"
                    "ServerAliveCountMax=3"
                    "k8s-${k8sDefaultCluster.name}"
                  ];
                  Restart = "always";
                  RestartSec = "10s";
                };
              };

              # ── Nix & dynamic binary compatibility inside the VM ────────
              nix = {
                settings = {
                  experimental-features = [
                    "nix-command"
                    "flakes"
                  ];
                  trusted-users = [
                    "root"
                    "@wheel"
                  ];
                  # Builds unpack on the writable store volume (256 GiB,
                  # sparse, recreated each VM start), not the default /tmp,
                  # which is the guest's root tmpfs: ~5.9 GB of RAM that
                  # agents and every build share. Builds kept overflowing it:
                  # istioctl's tests (2026-12-02, worked around with doCheck =
                  # false in modules/kubernetes/node/_overlay.nix) and a
                  # KubeVirt guest's disk image (2026-12-04). A bigger tmpfs
                  # was rejected: it is RAM, and the 12 GiB here is all
                  # Strata leaves. The volume is a sparse image on
                  # dandelion0's SMR /data, so big builds are slower than in
                  # RAM, but they finish.
                  build-dir = "/nix/.rw-store/build";
                };
                channel.enable = false;
              };
              # And a build directory in RAM (the root tmpfs), for builds
              # known to fit that the volume makes slow: writing a VM disk
              # image onto the SMR-backed volume ran past 18 minutes against
              # 45 s here, peaking at 3.4 GB (2026-12-04). Ask for it per
              # build, `--option build-dir /var/lib/nix-build-ram`, as
              # `just k8s vm-install` does. Root-owned because Nix refuses a
              # world-writable build-dir, which rules out /tmp itself.
              systemd.tmpfiles.rules = [
                "d /nix/.rw-store/build 0755 root root -"
                "d /var/lib/nix-build-ram 0755 root root -"
              ];

              programs.nix-ld.enable = true;

              # Commits made by agents in herdr are attributed to them, not to
              # the operator. System-wide (/etc/gitconfig), so it holds for
              # every agent and survives a fresh home. The address is the
              # app's bot noreply address, which GitHub links to the app.
              # herdr-seed-config strips the operator's old identity and gh
              # helper from ~/.gitconfig, which would otherwise win.
              #
              # The credential helper list starts with "" to drop any helper
              # set earlier, so pushes over https only ever use the app.
              programs.git = {
                enable = true;
                config = {
                  user = {
                    name = "Shamrock Agents";
                    email = "${githubApp.botUserId}+${githubApp.slug}[bot]@users.noreply.github.com";
                  };
                  credential."https://github.com".helper = [
                    ""
                    "${herdrGitCredential}/bin/herdr-git-credential"
                  ];
                };
              };

              # Keep global npm installs (including `pi install npm:...`) on
              # persistent /home/shamrock instead of the read-only /nix/store
              # nodejs prefix, and expose user-installed CLIs on PATH.
              environment.localBinInPath = true;
              environment.sessionVariables = {
                NPM_CONFIG_PREFIX = "$HOME/.local/npm";
                PATH = [ "$HOME/.local/npm/bin" ];
                # Every cluster's admin kubeconfig, read-only from the
                # secrets share; each talks to 127.0.0.1:6443, the local end
                # of `ssh k8s-<cluster>` (held by `k8s-api-forward` below).
                KUBECONFIG = lib.concatMapStringsSep ":" (c: "/run/secrets/kubeconfig-${c.name}") k8sClusters;
              };

              # ── Herdr core + coding agents + developer toolchain ────────
              environment.systemPackages = with pkgs; [
                # Persistent terminal runtime (`hc` / `herdr-core`)
                unstable.herdr-core

                # Coding agents (claude-code 2.1.327+, pi 1.5.2+, and opencode
                # speak OSC 7501 natively for Herdr's agent status sidebar)
                unstable.claude-code
                unstable.antigravity-cli
                unstable.pi-coding-agent
                unstable.opencode

                # Core dev tools agents rely on
                git
                # gh, as the app (see herdrGh)
                herdrGh
                herdrGhToken
                ripgrep
                fd
                jq
                yq-go
                curl
                wget
                just
                neovim
                tmux
                nushell
                nodejs
                bun
                python3
                uv
                gcc
                gnumake
                pkg-config
                nixfmt
                btop
                unzip
                gnutar
                gzip
                openssh
                wireguard-tools
                libsecret

                # Kubernetes clusters (see KUBECONFIG above)
                kubectl
                kubernetes-helm
                cilium-cli
                # KubeVirt's client, at the cluster's version
                # (modules/kubernetes/virtctl.nix)
                inputs.self.packages.x86_64-linux.virtctl
              ];

              # ── Seed Pi model config, SSH aliases, MCP & agent docs ─────
              #
              # User-editable model/settings files and ~/.ssh/config are seeded
              # without clobbering customizations; fleet-managed artifacts
              # (~/.ssh/config.d/herdr-agents.conf, global agent guides, Herdr
              # templates, and the nanokvm-* MCP server entries) are
              # refreshed on every boot so IPAM host and tool additions
              # propagate automatically.
              systemd.services.herdr-seed-config = {
                description = "Seed Pi LLM config, SSH aliases, MCP servers, and agent docs for shamrock";
                wantedBy = [ "multi-user.target" ];
                after = [ "home-shamrock.mount" ];
                requires = [ "home-shamrock.mount" ];
                path = [ pkgs.jq ];
                serviceConfig = {
                  Type = "oneshot";
                  User = "shamrock";
                  Group = "users";
                };
                script = ''
                  mkdir -p \
                    /home/shamrock/.pi/agent \
                    /home/shamrock/.gemini/config \
                    /home/shamrock/.claude \
                    /home/shamrock/.config/opencode \
                    /home/shamrock/.config/herdr-core/templates \
                    /home/shamrock/.local/npm/bin
                  # git and gh authenticate as the GitHub App now. Strip what
                  # `gh auth login` / `gh auth setup-git` left in ~/.gitconfig
                  # (the operator's credential helper) and the old identity,
                  # both of which would override /etc/gitconfig.
                  if [ -e /home/shamrock/.gitconfig ]; then
                    for key in \
                      credential.https://github.com.helper \
                      credential.https://gist.github.com.helper \
                      user.name \
                      user.email; do
                      ${pkgs.git}/bin/git config --global --unset-all "$key" || true
                    done
                    ${pkgs.git}/bin/git config --global --remove-section credential.https://github.com 2>/dev/null || true
                    ${pkgs.git}/bin/git config --global --remove-section credential.https://gist.github.com 2>/dev/null || true
                  fi

                  mkdir -p /home/shamrock/.ssh/config.d /home/shamrock/.ssh/certs
                  chmod 0700 /home/shamrock/.ssh /home/shamrock/.ssh/config.d /home/shamrock/.ssh/certs

                  cp ${herdrSshAgentsConf} /home/shamrock/.ssh/config.d/herdr-agents.conf
                  chmod 0600 /home/shamrock/.ssh/config.d/herdr-agents.conf

                  if [ ! -e /home/shamrock/.ssh/config ]; then
                    printf 'Include ~/.ssh/config.d/*.conf\n' > /home/shamrock/.ssh/config
                    chmod 0600 /home/shamrock/.ssh/config
                  elif ! grep -qF 'Include ~/.ssh/config.d/*.conf' /home/shamrock/.ssh/config; then
                    tmp="$(mktemp /home/shamrock/.ssh/config.XXXXXX)"
                    {
                      printf 'Include ~/.ssh/config.d/*.conf\n\n'
                      cat /home/shamrock/.ssh/config
                    } > "$tmp"
                    chmod 0600 "$tmp"
                    mv "$tmp" /home/shamrock/.ssh/config
                  fi

                  pi_models="/home/shamrock/.pi/agent/models.json"
                  if [ -s "$pi_models" ] && jq -e 'type == "object"' "$pi_models" >/dev/null 2>&1; then
                    tmp="$(mktemp /home/shamrock/.pi/agent/models.json.XXXXXX)"
                    jq --slurpfile seed ${piModelsJson} \
                      '.["$schema"] //= $seed[0]["$schema"] | .providers = ((.providers // {}) + {dandelion0: $seed[0].providers.dandelion0})' \
                      "$pi_models" > "$tmp"
                    chmod 0644 "$tmp"
                    mv "$tmp" "$pi_models"
                  else
                    cp ${piModelsJson} "$pi_models"
                    chmod 0644 "$pi_models"
                  fi

                  if [ ! -e /home/shamrock/.pi/agent/settings.json ]; then
                    cp ${piSettingsJson} /home/shamrock/.pi/agent/settings.json
                    chmod 0644 /home/shamrock/.pi/agent/settings.json
                  fi

                  if [ ! -e /home/shamrock/.config/opencode/opencode.json ]; then
                    cp ${opencodeJson} /home/shamrock/.config/opencode/opencode.json
                    chmod 0644 /home/shamrock/.config/opencode/opencode.json
                  fi

                  # Global agent rules across agy, claude, pi, and opencode so
                  # agents started in any directory discover the fleet SSH
                  # aliases, agent-diag subcommands, Tier 2 grants, and NanoKVM
                  # MCP.
                  for dst in \
                    /home/shamrock/.gemini/config/GEMINI.md \
                    /home/shamrock/.claude/CLAUDE.md \
                    /home/shamrock/.pi/agent/AGENTS.md \
                    /home/shamrock/.config/opencode/AGENTS.md; do
                    cp ${herdrGlobalAgentDoc} "$dst"
                    chmod 0644 "$dst"
                  done

                  # Herdr templates (refreshed on boot so fleet documentation
                  # stays in sync with IPAM).
                  cp ${herdrTemplateClaude} /home/shamrock/.config/herdr-core/templates/claude.md
                  chmod 0644 /home/shamrock/.config/herdr-core/templates/claude.md
                  cp ${herdrTemplateAgy} /home/shamrock/.config/herdr-core/templates/agy.md
                  chmod 0644 /home/shamrock/.config/herdr-core/templates/agy.md
                  cp ${herdrTemplatePi} /home/shamrock/.config/herdr-core/templates/pi.md
                  chmod 0644 /home/shamrock/.config/herdr-core/templates/pi.md
                  cp ${herdrTemplateOpencode} /home/shamrock/.config/herdr-core/templates/opencode.md
                  chmod 0644 /home/shamrock/.config/herdr-core/templates/opencode.md

                  # Non-destructively register the nanokvm-* servers in agy's
                  # ~/.gemini/config/mcp_config.json, Claude Code's
                  # ~/.claude.json, opencode and pi, preserving any existing
                  # keys or servers.
                  agy_mcp="/home/shamrock/.gemini/config/mcp_config.json"
                  tmp="$(mktemp /home/shamrock/.gemini/config/mcp_config.json.XXXXXX)"
                  if [ -s "$agy_mcp" ] && jq -e 'type == "object"' "$agy_mcp" >/dev/null 2>&1; then
                    jq --argjson kvms '${nanokvmMcpServers}' \
                      '.mcpServers = ((.mcpServers // {}) + ($kvms | map_values({url: .})))' "$agy_mcp" > "$tmp"
                  else
                    jq -n --argjson kvms '${nanokvmMcpServers}' \
                      '{mcpServers: ($kvms | map_values({url: .}))}' > "$tmp"
                  fi
                  chmod 0644 "$tmp"
                  mv "$tmp" "$agy_mcp"

                  claude_cfg="/home/shamrock/.claude.json"
                  if [ -s "$claude_cfg" ] && jq -e 'type == "object"' "$claude_cfg" >/dev/null 2>&1; then
                    tmp="$(mktemp /home/shamrock/.claude.json.XXXXXX)"
                    jq --argjson kvms '${nanokvmMcpServers}' \
                      '.mcpServers = ((.mcpServers // {}) + ($kvms | map_values({type: "http", url: .})))' "$claude_cfg" > "$tmp"
                    chmod 0600 "$tmp"
                    mv "$tmp" "$claude_cfg"
                  fi

                  opencode_cfg="/home/shamrock/.config/opencode/opencode.json"
                  if [ -s "$opencode_cfg" ] && jq -e 'type == "object"' "$opencode_cfg" >/dev/null 2>&1; then
                    tmp="$(mktemp /home/shamrock/.config/opencode/opencode.json.XXXXXX)"
                    jq --slurpfile seed ${opencodeJson} --argjson kvms '${nanokvmMcpServers}' \
                      '.["$schema"] //= $seed[0]["$schema"]
                       | .model //= $seed[0].model
                       | .providers = ((.providers // {}) + {dandelion0: $seed[0].providers.dandelion0})
                       | .mcp.servers = ((.mcp.servers // {}) + ($kvms | map_values({type: "remote", url: .})))' \
                      "$opencode_cfg" > "$tmp"
                    chmod 0644 "$tmp"
                    mv "$tmp" "$opencode_cfg"
                  fi

                  # pi's user-level MCP config. Without it, pi agents fell
                  # back to hand-rolled curl JSON-RPC against the proxy and
                  # had to save screenshots to disk to look at them; native,
                  # they get the images inline. `deferred` keeps the 6 tools
                  # per KVM out of every prompt until tool_search loads one.
                  pi_mcp="/home/shamrock/.pi/agent/mcp.json"
                  mkdir -p /home/shamrock/.pi/agent
                  tmp="$(mktemp /home/shamrock/.pi/agent/mcp.json.XXXXXX)"
                  if [ -s "$pi_mcp" ] && jq -e 'type == "object"' "$pi_mcp" >/dev/null 2>&1; then
                    jq --argjson kvms '${nanokvmMcpServers}' \
                      '.mcpServers = ((.mcpServers // {}) + ($kvms | with_entries(.value = {url: .value, exposure: "deferred", description: ("NanoKVM console (screenshot, keyboard, mouse) of " + (.key | ltrimstr("nanokvm-")))})))' "$pi_mcp" > "$tmp"
                  else
                    jq -n --argjson kvms '${nanokvmMcpServers}' \
                      '{mcpServers: ($kvms | with_entries(.value = {url: .value, exposure: "deferred", description: ("NanoKVM console (screenshot, keyboard, mouse) of " + (.key | ltrimstr("nanokvm-")))}))}' > "$tmp"
                  fi
                  chmod 0644 "$tmp"
                  mv "$tmp" "$pi_mcp"
                '';
              };
            };
        };
      };
  };
}
