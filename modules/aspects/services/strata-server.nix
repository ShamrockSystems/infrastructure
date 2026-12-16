# Strata on dandelion0: the inference server for Qwen3.8-Flash-Next, faster
# than llama.cpp's (services/llama-server.nix). It starts at boot, on
# localhost:8081, and clients reach it through LiteLLM
# (services/llm-gateway.nix) by the model name below.
#
#   unit                cards              model
#   strata-flash-next   CUDA1-3 (3 P40s)   Qwen3.8-Flash-Next UD-IQ4_XS, 512K (YaRN x2) + MTP
#
# The llama-* units that use port 8081 conflict with it (they declare it;
# Conflicts= works both ways): starting one of them by hand stops Strata until
#
#   sudo systemctl start strata-flash-next
#
# or a reboot. The P4000 isn't Strata's, so llama-qwen4-35b-p4000 runs beside
# it at boot (and llama-9b-p4000 by hand). Since 2026-12-01 all three P40s
# are, so llama-inkling-p40 (CUDA2) is a by-hand unit that stops Strata, like
# the 8081 ones: the unit conflicts with every llama unit that shares one of
# its cards (`others` below).
# A switch that changes this unit restarts it: ~2.5 minutes of reloading from
# the NVMe (4-9 from the HDD).
#
# Measured 2026-12-01 (engine 0.1.70 at 8db8753, kernel 6.18.64, NVIDIA
# 580.178.04; the same clients as below, scripts and every number in
# dandelion0:/data/bench/opus/RESULTS.md):
#
#                                        decode   prompt tok/s 3.7K / 15K
#   0.1.66, 2 P40s, 256K (until now)      46.6    361-417 / 525
#   0.1.70, 3 P40s, 256K                  50.5    304-349 / 575-580
#   0.1.70, 3 P40s, 512K YaRN x2  <-      49.5    363-414 / 589-591
#   0.1.70, 3 P40s, 1M YaRN x4            48.3    292-333 / 535-541
#   0.1.70, 3 P40s, 256K, UD-Q4_K_XL      42.2    274-301 / 524-550
#
# All of the context's K/V stays on the cards even at 1M, with 99.5% of the
# routed mass still in the expert caches. A needle test (three codes at 10,
# 50 and 90% of the prompt) read 478,607 tokens in 673 s at 512K and
# 1,005,509 in 1962 s at 1M, all three codes back in order each time; a
# follow-up turn then started in 1 s from the cache and decoded at 33.6 and
# 27.0 tok/s. 512K is the default because YaRN is static: it rescales every
# position, short prompts included, and Qwen's card advises the smallest
# factor that covers the context in use. Its short-prompt speed is unchanged.
#
# Several agents at once: one slot is best. Other conversations are parked
# in RAM (the conversation cache) and resume without being read again.
# Simulated agents (inkling/agentsim: output tok/s in all, median turn):
#
#                                        4 agents, contexts to 24K / 44K
#   1 slot, 256K / 512K                   18.2, 91 s  /  18.7, 88 s
#   4 slots, 256K                         17.1, 103 s /  -
#   2 slots, 512K                         -           /  14.7, 127 s
#
# Slots reuse less of the cache (345K of 628K prompt tokens at two slots,
# against 485K at one), so they re-read history. Slots with --kv-resident
# below the context (K/V streamed from pinned RAM) hung or died at start.
#
# llama.cpp b12900 with -sm tensor over the three P40s (P2P, NCCL), every
# expert on the cards and its MTP head alone on the P4000, decoded at 45 and
# served short-context agents more fairly (4 agents: 21.8 tok/s, 9 s to the
# first token, against 78 s here), but holds only ~256K of K/V on the cards
# in all, and at 44K contexts managed 10.0 tok/s against 18.7 here: its
# prompts slow to 172 tok/s by 147K deep. ik_llama.cpp has no graph split
# for this model (22-26 tok/s layer split). UD-Q4_K_XL (closer to BF16)
# runs at the speed above, with ~89 GB of RAM held; Q5_K_XL and larger
# don't fit in RAM beside the PLE table.
#
# The text below, down to "State the engine reads", is from the two-card
# layout of November.
#
# The engine is loaded with a refusal-direction control vector
# (refusalVector below), off by default. A request turns it on with
# "experimental_speed_projection": true at the top level of its body (not
# inside "sampling"). Switching drops the conversation cache once. Off, the
# output is token for token the stock model's.
#
# Strata (github.com/Niko1221/Strata) is built around a MoE engine whose
# experts live in RAM, with the hottest of them cached on the GPUs and the
# rest computed on the CPU. Pascal is an experimental path: CUDA 12, built
# with STRATA_EXPERIMENTAL_SM60. A layer split across the two P40s, so each
# card runs half the layers and caches their experts:
#
#   load       2m20s measured 2026-12-16 (55.43 GiB of experts at 2.24 GiB/s
#              off the NVMe; ~85 GB of RAM held while it runs, 18.29 GiB of
#              expert cache in VRAM). Off the HDD it was 4-9 min; since
#              2026-12-16 the GGUF, pack and MTP state live on the NVMe
#              (/nvme; the old copies are kept on /data for now).
#   resident   14,486 of 24,576 expert pairs on the GPUs, the rest on the CPU
#
# Measured 2026-11-13 by one client against both servers: six streamed chats
# (400-token replies, decode = tokens after the first over the time after
# it), and fresh random-word prompts timed to the first token.
#
#                                   decode tok/s   prompt tok/s 3.7K / 15K
#   strata-flash-next (2x P40)         45-46          360-410 / 530
#   llama-flash-next (all four)        33-34          265-270 / 247
#
# Decode speed depends heavily on the text: it is mostly how many MTP drafts
# are accepted, and in the run above one of its two prompts decoded at 47-51
# and the other at 39-42. The 45-46 can't be reproduced, because its prompts
# weren't kept. On 2026-11-23 (kernel 6.18.64, NVIDIA 580.178.04, the 0.2.13
# pack) both engines ran the same six fixed topics with 400-token replies,
# back to back, through LiteLLM. Each figure is the mean decode tok/s:
#
#                                   think on, t=0.7   think off, greedy
#   0.2.20 (engine 0.1.66)              38.6              42.2
#   0.2.13 (engine 0.1.59.1, old build) 36.1              39.1
#   prompts on 0.2.20: 370 / 520 tok/s at 4K / 16K
#
# 0.2.20 is the faster of the two. Each verify step takes 49-54 ms, against
# 55-61 ms for 0.1.59.1 now and 58-67 ms on 2026-11-13, so the new driver
# costs nothing. It accepts fewer drafts per step, but still comes out ahead.
# Thinking (on by default) and sampled requests (temperature > 0) each cost
# about 10% of decode because fewer drafts are accepted. Clients that want
# speed should send chat_template_kwargs.enable_thinking=false and omit
# temperature, or set it to 0. Load took 4-8.5 min.
#
# Thinking level: the chat template's own default is xhigh (and it maps
# "high" to xhigh), which on 2026-11-24 spent 23k reasoning tokens (394 s)
# on a coding question that low answered correctly in 2.0k (39 s) and
# medium in 2.3k. The run config's reasoning_effort sets low instead, for
# requests that name no level. A request that sends reasoning_effort,
# reasoning, or chat_template_kwargs.enable_thinking / reasoning_effort
# keeps its own (serve/server.py with_shared): pi always does, so pi's
# --thinking still decides. Chat settings POSTed to /settings would win
# over the config until a restart; they can't be saved, because they live
# beside the config in the store.
#
# Context: 256K (the native length), with all of its K/V on the cards. This
# model's K/V is small (128K of it took 0.52 GiB), so --kv-resident at the
# full context costs the expert caches little: on 2026-11-30 they still held
# 98.7% of the routed mass, against 99.0% at 128K with 32K resident. Six
# streamed 400-token chats (thinking off, t=0.7) and fresh random-word
# prompts, 0.2.20, scripts in /data/bench:
#
#                                decode   prompt tok/s 3.7K / 15K / 75K
#   128K, 32K resident            44.4        267 / 511-545 / -
#   256K, all resident            46.6    361-417 / 525     / 673-726
#
# Also tried, 2026-11-30, and left out:
#
#   All three P40s (the third replaced the P100): every expert resident,
#   46.9 decode at 128K and 47.5 at 256K with prompts 398 / 578 -- 2% over
#   two cards at 256K, so the third card serves Inkling instead.
#   UD-Q4_K_XL (a pack made in 44 s with terminal/tools/iq_pack.py
#   --compat-bf16; GGUF and pack since deleted) on three P40s: 99.3% of the
#   routed mass resident, 44.5 decode warm, prompts 277 / 534-576 / 929-950,
#   ~85 GB of RAM. Closer to BF16 at two-card IQ4_XS speed, but needs all
#   three cards. Both three-card runs stalled for minutes on their first
#   requests after loading while the arena was still being read.
#   "parallel": 4 (batch slots), the agent workload of
#   services/llama-server.nix (4 agents, 4 turns, contexts to 24K):
#
#                       one stream   4 at once   agents: output tok/s, turn
#     1 slot (queued)      46.6          -            19.6, 76 s
#     2 P40s, 4 slots      40.2        4 x 13.3       18.0, 92 s
#     3 P40s, 4 slots      16.9        4 x 17.2       21.4, 78 s
#
#   On two cards the slots' sessions (1.86 GiB each per card) shrink the
#   expert caches; on three the slots are pipelined across the stages and one
#   stream alone crawls.
#
# Tried earlier, and left out:
#
#   P100 + both P40s, --layer-split 12,30 with STRATA_STAGE_TRIM=1: 94% of
#   the experts resident, decode 46-48, prompts 330 / 540 -- no real gain for
#   a third card. `auto` placement on three cards put 42 of 48 layers on the
#   16 GB P100, which left the P40s half empty.
#
#   A build from a checkout (Strata's flake with CUDA 12.9, gcc 14,
#   -march=native) decoded at only 22-25 tok/s, and on three cards stalled
#   on long prompts until the watchdog killed the engine, also with
#   --pipeline-windows 2. The build below (nixpkgs' gcc, STRATA_PORTABLE) runs
#   the same commit, cards and pack at the speeds above, under this unit and
#   from the checkout's server alike; NUMA policy made no difference.
#
# State the engine reads, made once by Strata's own setup from the llama.cpp
# unit's GGUF files, at 0.2.13 (13eedf55). The 0.2.20 engine is run against
# these unchanged (the pack writer, terminal/tools/iq_pack.py, writes the same
# files); if it refuses them, rebuild them at `src`'s commit:
#
#   /nvme/strata/packs/unsloth-ud-iq4_xs   the pack: index, dense weights,
#                                          tokenizer (1.4 GB)
#   /nvme/strata/mtp/rt                    the MTP draft layer (6.5 GB)
#
# To rebuild them (from a checkout of that commit, in a shell
# with CUDA 12, cmake, ninja, python3 and uv, and a python3 -m venv .venv):
#
#   STRATA_EXPERIMENTAL_SM60=1 ./setup.sh --family unsloth --model UD-IQ4_XS \
#     --gguf-dir /nvme/models/qwen3.8-flash-next/UD-IQ4_XS --gpus 1,3 --cuda 12 \
#     --build --no-start --yes --data-dir /nvme/strata --vision no --no-browser
{ ... }:
{
  den.aspects.strata-server = {
    nixos =
      {
        config,
        pkgs,
        lib,
        ...
      }:
      let
        # Strata's port; the by-hand llama units on it take it over.
        port = 8081;
        # Its cards, in nvidia-smi numbering (the three P40s).
        gpus = [
          1
          2
          3
        ];
        data = "/nvme/strata";
        models = "/nvme/models/qwen3.8-flash-next";

        # Strata main after 0.2.23 (engine 0.1.70), as measured 2026-12-01.
        # Since 0.2.16 the engine is under engine/, and the server and its
        # data under terminal/.
        src = pkgs.fetchFromGitHub {
          owner = "Niko1221";
          repo = "Strata";
          rev = "8db8753d55850a1e36cf61db19faf8f08fa90f30";
          hash = "sha256-D0bjiWpbitgb/ZixLxbAYhsjLlfp62uzqU1HZbzm6II=";
        };

        # nixpkgs' default cudaPackages is 12.x on this host and targets 6.0
        # and 6.1 (dandelion0.nix). CUDA 13 cannot compile for Pascal.
        inherit (pkgs) cudaPackages;

        engine = cudaPackages.backendStdenv.mkDerivation {
          pname = "strata-engine";
          version = "0.1.70";
          inherit src;

          # The CMake project is engine/, not the repository root.
          cmakeDir = "../engine";

          nativeBuildInputs = [
            pkgs.cmake
            pkgs.ninja
            cudaPackages.cuda_nvcc
            pkgs.autoAddDriverRunpath
          ];
          buildInputs = with cudaPackages; [
            cuda_cudart
            cuda_cccl
            libcublas
          ];

          cmakeFlags = [
            (lib.cmakeBool "STRATA_ENABLE_CUDA" true)
            (lib.cmakeBool "STRATA_BUILD_TESTS" false)
            # Admits compute capability 6.x and compiles the Pascal paths.
            (lib.cmakeBool "STRATA_EXPERIMENTAL_SM60" true)
            # An AVX2 baseline for ggml's CPU backend, rather than whatever
            # CPU happens to build it. Strata picks its own AVX kernels at
            # run time either way.
            (lib.cmakeBool "STRATA_PORTABLE" true)
            (lib.cmakeFeature "CMAKE_CUDA_ARCHITECTURES" "60;61")
          ];
          ninjaFlags = [ "strata" ];

          # No install rules upstream. The server reads BUILD.json beside the
          # engine for its version and the architectures it holds code for.
          # libstrata_kq.so is built only with -DSTRATA_MMQ=ON (off by
          # default since 0.2.16), as tools/packaging/build_cuda_linux.sh does.
          installPhase = ''
            runHook preInstall
            install -Dm755 -t $out/bin strata
            if [ -f libstrata_kq.so ]; then install -Dm755 -t $out/bin libstrata_kq.so; fi
            echo '${
              builtins.toJSON {
                source = "local";
                version = "0.1.70";
                archs = [
                  60
                  61
                ];
                vision = "none";
                toolkit = 12;
              }
            }' > $out/bin/BUILD.json
            runHook postInstall
          '';
        };

        # The server is plain Python: the stdlib plus these (requirements.txt).
        python = pkgs.python3.withPackages (
          ps: with ps; [
            numpy
            jinja2
            regex
            pyyaml
            tqdm
            requests
            pillow
            psutil
          ]
        );

        stateDir = "/var/lib/strata";

        # The control vector Strata ships as its "experimental speed
        # projection": one direction per layer, which the engine projects out
        # of the residual stream after layers 4-44 (h -= (h.v) v). Its package
        # describes it as a refusal direction. Made from the original
        # Flash-Next's activations and measured by its authors on Unsloth's
        # UD-Q2_K_XL. The same bytes as
        # huggingface.co/cjxzdzh/Qwen3.8-Flash-Next-refusal-direction-qwen4exp-cvec
        # (sha256 ef0724c5...).
        refusalVector = "${src}/terminal/data/experimental-speed-projection/Qwen3.8-Flash-Next-experimental-speed-projection.gguf";

        # The run config Strata's setup wrote for this layout, with the store
        # paths in place of the checkout's.
        mkRunConfig =
          name: modelName:
          pkgs.writeText "${name}.json" (
            builtins.toJSON {
              exe = "${engine}/bin/strata";
              args = [
                "--pack"
                "${data}/packs/unsloth-ud-iq4_xs"
                "--native"
                "${models}/UD-IQ4_XS/Qwen3.8-Flash-Next-UD-IQ4_XS-00001-of-00003.gguf"
                # Which experts are hottest, so the GPU caches hold those.
                "--expert-profile"
                "${src}/terminal/data/expert-profile.bin"
                "--expert-cache"
                "auto"
                "--prefill"
                "auto"
                # MTP drafts up to 4 tokens ahead.
                "--spec"
                "4"
                "--spec-min-p"
                "0.5"
                "--mtp"
                "${data}/mtp/rt"
                # Twice the trained 262,144 positions, by YaRN (header).
                "--max-context"
                "524288"
                "--rope-scaling"
                "yarn"
                "--rope-scale"
                "2"
                "--kv"
                "int8"
                # The 29 GB PLE table is gathered at random; holding it in
                # RAM keeps prompt reads off the disk.
                "--ple-io"
                "ram"
                # All of the context's KV on the cards (header).
                "--kv-resident"
                "524288"
                # The refusal vector, as Strata's setup loads it. Whether a
                # request uses it is up to the request (sampling below).
                "--control-vector-scaled"
                "${refusalVector}:1.0"
                "--control-vector-layer-range"
                "4"
                "44"
                "--cvec-mode"
                "project"
                "--cvec-dir"
                "per-layer"
              ];
              # Defaults for requests that leave a key out; a request's own
              # value wins. The vector stays off unless a request sends
              # "experimental_speed_projection": true.
              sampling = {
                experimental_speed_projection = false;
              };
              # The thinking level for requests that name none (header).
              reasoning_effort = "low";
              cwd = stateDir;
              tokenizer = "${data}/packs/unsloth-ud-iq4_xs/tokenizer";
              model_name = modelName;
              log = "${stateDir}/${name}.log";
              cuda = 12;
              env = {
                # setup's choice when every expert is in RAM.
                STRATA_ROUTE_TAIL_SKIP = "0";
                STRATA_ROUTE_PRIOR = "0";
                STRATA_KVA = "0";
              };
              # The three P40s, as nvidia-smi numbers them. The server sets
              # the engine's CUDA_DEVICE_ORDER and CUDA_VISIBLE_DEVICES itself.
              gpu = gpus;
              layer_split = "auto";
              open_browser = false;
            }
          );

        # Each becomes systemd unit strata-<name>, serving the model by this
        # name.
        servers = {
          flash-next = "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata";
        };

        # The server takes its key from the environment, not a file.
        mkStart =
          name: runConfig:
          pkgs.writeShellScript "strata-${name}" ''
            STRATA_API_KEY="$(< "$CREDENTIALS_DIRECTORY/api-key")"
            export STRATA_API_KEY
            exec ${python}/bin/python ${src}/terminal/serve/server.py \
              --engine strata --config ${runConfig} \
              --host 127.0.0.1 --port ${toString port} --offline
          '';

        # The other Strata units share the port, and so do some llama units,
        # which declare their own conflict with this one (llama-server.nix).
        # The llama units on any of Strata's cards (by their
        # CUDA_VISIBLE_DEVICES) are added here; Conflicts= works both ways.
        onOurCards =
          n:
          lib.hasPrefix "llama-" n
          &&
            lib.intersectLists (map toString gpus) (
              lib.splitString "," (config.systemd.services.${n}.environment.CUDA_VISIBLE_DEVICES or "")
            ) != [ ];
        others =
          name:
          map (n: "${n}.service") (
            lib.filter (n: (lib.hasPrefix "strata-" n && n != "strata-${name}") || onOurCards n) (
              builtins.attrNames config.systemd.services
            )
          );

        mkServer = name: runConfig: {
          description = "Strata server: ${name}";
          after = [ "network.target" ];
          wantedBy = [ "multi-user.target" ];
          conflicts = others name;

          environment = {
            STRATA_EXPERIMENTAL_SM60 = "1";
            PYTHONDONTWRITEBYTECODE = "1";
          };

          unitConfig.RequiresMountsFor = [
            data
            models
          ];

          serviceConfig = {
            Type = "idle";
            ExecStart = mkStart name runConfig;
            # The key llama-server.nix declares, shared by every unit.
            LoadCredential = [ "api-key:${config.sops.secrets."llama-server/api-key".path}" ];

            Restart = "on-failure";
            RestartSec = 30;
            # Stopping waits on a 55 GiB arena being unpinned.
            TimeoutStopSec = 120;

            # The PLE table is mlocked, and the expert arena pinned.
            LimitMEMLOCK = "infinity";

            NUMAPolicy = "interleave";
            NUMAMask = "all";

            StateDirectory = "strata";
            WorkingDirectory = stateDir;

            PrivateDevices = false;

            # As the llama.cpp units, less ProcSubset=pid and
            # ProtectProc=invisible: Strata sizes its RAM budget and CPU pool
            # from /proc/meminfo and /proc/cpuinfo.
            DynamicUser = true;
            CapabilityBoundingSet = "";
            RestrictAddressFamilies = [
              "AF_INET"
              "AF_INET6"
              "AF_UNIX"
            ];
            NoNewPrivileges = true;
            PrivateMounts = true;
            PrivateTmp = true;
            PrivateUsers = true;
            ProtectClock = true;
            ProtectControlGroups = true;
            ProtectHome = true;
            ProtectKernelLogs = true;
            ProtectKernelModules = true;
            ProtectKernelTunables = true;
            ProtectSystem = "strict";
            MemoryDenyWriteExecute = true;
            LockPersonality = true;
            RemoveIPC = true;
            RestrictNamespaces = true;
            RestrictRealtime = true;
            RestrictSUIDSGID = true;
            SystemCallArchitectures = "native";
            SystemCallFilter = [
              "@system-service"
              "~@privileged"
            ];
            SystemCallErrorNumber = "EPERM";
            ProtectHostname = true;
          };
        };
      in
      {
        systemd.services = lib.mapAttrs' (
          name: modelName: lib.nameValuePair "strata-${name}" (mkServer name (mkRunConfig name modelName))
        ) servers;

        # On LiteLLM's list (llm-gateway.nix), with the key it presents.
        services.litellm.settings.model_list = lib.mapAttrsToList (_: modelName: {
          model_name = modelName;
          litellm_params = {
            model = "openai/${modelName}";
            api_base = "http://127.0.0.1:${toString port}/v1";
            api_key = "os.environ/BACKEND_API_KEY";
            # Strata natively handles reasoning_effort (none/low/medium/high/xhigh);
            # LiteLLM rejects it on custom openai/ models unless explicitly allowed.
            allowed_openai_params = [ "reasoning_effort" ];
          };
        }) servers;
      };
  };
}
