# llama-server on dandelion0: one systemd unit per model and card layout, each
# an OpenAI-compatible server on localhost. Clients reach them through LiteLLM
# (services/llm-gateway.nix: base URL, key, and the port map), by model name.
#
#   unit                  port   cards            model                        starts
#   llama-qwen4-35b-p4000 8084   CUDA0 (P4000)    Qwen4-35B-A3B 4-bit, 32K,    at boot
#                                                 MoE cache + BF16 engram + MTP
#   llama-9b-p4000        8082   CUDA0 (P4000)    Qwen3.5-9B 4-bit, 96K        by hand
#   llama-inkling-p40     8083   CUDA2 (P40)      Inkling-2-Mini 4-bit, 4x64K  by hand
#   llama-flash-next      8081   all four         Qwen3.8-Flash-Next, 160K+MTP by hand
#   llama-27b-p40         8081   CUDA3 (P40)      Qwen3.8-27B 4-bit, 262K      by hand
#   llama-27b-2p40        8081   CUDA1+3 (P40s)   Qwen3.8-27B 8-bit, 262K+MTP  by hand
#   llama-27b-1m          8081   CUDA1+3 (P40s)   Qwen3.8-27B 5-bit, 1M (YaRN) by hand
#   llama-dsv41           8081   all four         DeepSeek-V4.1-Flash 1-bit,   by hand
#                                                 128K+DSpark, experts in RAM
#
#   sudo systemctl start llama-27b-2p40      # stop / status / journalctl -u ...
#
# Each unit conflicts with every other that shares its port or any of its
# cards, so starting one stops those. The 8081 units also conflict with
# strata-flash-next (services/strata-server.nix), which holds 8081 from boot:
# starting one by hand swaps it in for Strata until Strata is started again
# or the host reboots. llama-flash-next uses the P4000 too, so it stops the
# 9B as well. Strata holds all three P40s since 2026-12-01, so it also
# conflicts with llama-inkling-p40 (declared in strata-server.nix, from the
# cards), which swaps Inkling in for Strata the same way. llama-dsv41 uses
# all four cards and 8081, so it conflicts with everything on them.
# llama-qwen4-35b-p4000 holds the P4000 (8084) at boot, beside Strata; the
# 9B (8082), flash-next and dsv41 use the P4000 too, so starting any of them
# stops Qwen4 (9B leaves Strata alone; flash-next and dsv41 stop it too).
#
# CUDA2 was a Tesla P100 (16 GB) until 2026-11-30, when a third P40 replaced
# it; the P100's 27B unit went with it. Measurements below that name the P100
# are from before then.
#
# Each unit takes the key LiteLLM presents as --api-key-file. Every unit
# answers 503 until its model has loaded off disk.
#
# ── DeepSeek-V4.1-Flash-1214 ─────────────────────────────────────────────────
#
# Unsloth's UD-IQ1_M GGUF (140 GB), on the NVMe (/nvme). Its experts (107 GB)
# don't fit the cards, so they stay in pinned host RAM (--load-mode none) and
# llama.cpp's MoE cache (docs/moe-cache.md) keeps the most used ones on the
# cards; a miss is copied over PCIe while its layer waits. The 28 GB Engram
# table is read from the NVMe on demand (--lazy-mode on). --ple points at the
# last shard of UD-IQ2_XXS, which carries the same table; UD-IQ1_M's own last
# shard was never downloaded.
#
#   cd /nvme/models/deepseek-v4.1-flash-1214
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/DeepSeek-V4.1-Flash-1214-GGUF --local-dir . \
#       --include 'UD-IQ1_M/*-0000[1-4]-of-00005.gguf' 'UD-IQ2_XXS/*-00006-of-00006.gguf' \
#         'dspark-DeepSeek-V4.1-Flash-1214-Q8_0.gguf'
#
# The DSpark draft (speculative decoding) runs on the P4000, so the unit stops
# the 9B. Its experts are requantized from MXFP4 to Q3_K to fit the card's
# 8 GB (7.4 -> 6.1 GiB), with the unit's own llama-quantize:
#
#   llama-quantize --allow-requantize --tensor-type 'ffn_.*_exps=q3_k' \
#     dspark-DeepSeek-V4.1-Flash-1214-Q8_0.gguf dspark-DeepSeek-V4.1-Flash-1214-Q8_0-expsQ3K.gguf Q8_0
#
# The layout puts the cache misses on the x16 links. The x8 card would copy
# them at half the rate, so it holds layers whose experts are all resident and
# caches nothing (LLAMA_MOE_CACHE_SPLIT weighs the cache per --device):
#
#   card                link      layers   experts
#   CUDA0 P4000 0a:00   Gen3 x8   -        (the draft, 6.1 GiB)
#   CUDA1 P40   0b:00   Gen3 x16  0-12     host, 18 GB cache
#   CUDA2 P40   42:00   Gen3 x8   13-19    resident
#   CUDA3 P40   43:00   Gen3 x16  20-39    host, 16.5 GB cache
#
# It runs llama-cpp-dsv41: b13304 with the Pascal patches in llama-cpp-pascal/
# (each says what it does and what it measured). Measured 2026-12-15, decode
# over six seeded chat answers (code, prose), prompt on unseen text:
#
#   step                                          decode tok/s  prompt tok/s
#   12 layers' experts resident + 21 GB cache     11.0          121 (3.5K)
#   x8 card resident-only, caches on x16 cards    12.1          120
#   + DSpark draft on the P4000                   14.9          120
#   + IQ codebooks in shared memory (0003)        15.5          120
#   + sparse flash attention (0004)               15.5          154 (3.5K), 155 (15K)
#   + cache split 1.1:1, CUDA graphs (0005)       16.3          154
#   this unit (128K, draft ubatch 512)            16.3          154, 163 (48K)
#
# Decode is ~19.5 tok/s on code, where the draft is accepted ~80% of the time,
# and ~14 on prose (~40%); 9 tok/s 48K tokens deep. Without the patches the
# sparse attention falls back to dense: prompts are ~45% slower at 15K tokens.
# Perplexity is the same with and without it.
#
# ── Qwen3.8-Flash-Next ───────────────────────────────────────────────────────
#
# Unsloth's UD-IQ4_XS GGUF (94 GB). It is the 4-bit quant whose weights fit the
# four cards' 72 GB of VRAM: the 28.8 GB n-gram/PLE table stays in host RAM,
# where it is only gathered from, and everything else goes to the GPUs.
# UD-Q4_K_XL is closer to BF16, but its experts are 77 GB, so 15 GB of them
# spill to DDR4 and decoding was ~25% slower.
#
# Alongside it is Unsloth's MTP head, a speculative draft. The main GGUF does
# not carry the MTP layer, so it is a separate 4 GB file. Since 2026-12-16
# the active quant and MTP head live on the NVMe
# (/nvme/models/qwen3.8-flash-next); the old copy is kept on /data for now,
# as is the unused UD-Q4_K_XL quant.
#
#   cd /nvme/models/qwen3.8-flash-next
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/Qwen3.8-Flash-Next-GGUF \
#       --include "UD-IQ4_XS/*" "mtp-Qwen3.8-Flash-Next-Q8_0.gguf" --local-dir .
#
# Context size is a VRAM trade against MTP. Decode tok/s below is the total
# over six chat answers (code, prose, a list), with a q8_0 KV cache:
#
#   context        MTP   where weights live                decode tok/s
#   131,072 (128K) yes   all on the GPUs                   34
#   163,840 (160K) yes   ~0.85 GB of experts in host RAM   32-33   <- this
#   131,072 (128K) no    all on the GPUs                   22
#
# 160K costs ~4% against 128K. At the full native 262K, several GB spill and
# MTP stops paying off: its draft has to ingest every prompt too, which made
# prompt processing ~40% slower. (262K was last measured before the P40 fix
# below, at ~30% slower than 160K.)
#
# MTP draft length, at 128K:
#
#   --spec-draft-n-max   1     2     3     4     6
#   decode tok/s         30.7  34.3  33.7  30.6  28.3   (accepted 90-61%)
#
# Loading takes ~9 minutes (98 GB off the HDD). Prompt processing runs at
# ~330 tok/s near empty context and ~270 at 8K.
#
# Where a token's time goes, profiled without MTP (22 tok/s, ~45 ms/token):
#
#   ~19 ms  matmuls over the always-active weights -- attention, DeltaNet,
#           hyper-connections, shared expert. Unsloth keeps these at Q8_0, and
#           every token reads all ~3.9 GB of them. "6B active" is ~5 GB read.
#   ~10 ms  the ten routed experts, mostly IQ3_S, which Pascal decodes
#           compute-bound at 55-110 GB/s
#    ~2 ms  the output head
#    ~8 ms  ~2,300 small kernels (norms, routing, element-wise)
#    ~5 ms  idle between cards
#
# Layer split runs the cards one after another, so only one card's bandwidth
# is in use at any moment. Tried, and no faster:
#
#   CUDA graphs         Patched in for Pascal: 22.7 vs 22.8 tok/s.
#   -sm tensor          Also splits the PLE table onto the GPUs (~90 GB for
#                       72) and ignores -ot. Does not load.
#   -sm row             Not supported for this model's buffers.
#   dropping the P4000  Three cards at 32K: 22 tok/s against 34, because
#                       experts spill to the CPU without its 8 GB.
#
# Until 2026-11-12 everything here ran at ~1/4 speed: the board asserted the
# PCIe power-brake pin (B30) on both P40s. Taped over; if a P40 is reseated
# and throughput drops to a quarter, check that first. nvidia-smi still
# reports full clocks while braked.
#
# Flags that are load-bearing:
#
#   -lzm off -lm none   llama.cpp's default reads tensors over 4 GiB lazily from
#                       disk. Here that is the PLE table, and /data is an SMR
#                       HDD, so every token became random reads: 2.6 tok/s
#                       instead of 12. These load it into RAM instead.
#   --fit on            Places layers across the four mismatched cards (and the
#                       MTP head with them), moving whatever does not fit to the
#                       CPU. Re-run at every start, so it follows whatever else
#                       is using VRAM.
#   --fit-target 256    The per-card headroom --fit leaves free. The default
#                       1024 MiB reserves 3 GB across the four cards and spills
#                       experts that would otherwise fit.
#   -devd CUDA3         The MTP head goes on the second P40, the card with room
#                       for it.
#
# ── Qwen3.8-27B ──────────────────────────────────────────────────────────────
#
# Dense, 64 layers: 16 x (3 Gated DeltaNet + 1 full attention). Only the 16
# attention layers keep a KV cache, but at the full native 262,144 tokens it is
# still 16 GiB at f16, 8.5 at q8_0 and 4.5 at q4_0 -- as large as the weights,
# so the cache type decides which quant fits. Measured at 262K, every layer on
# the one card (f16 KV fits nowhere):
#
#   card        KV (K/V)     largest UD quant that fits   VRAM used
#   P40 24 GB   q8_0/q8_0    Q4_K_S                       24.2 of 24 GiB
#   P40 24 GB   q8_0/q4_0    Q4_K_XL                <-    24.1
#   P40 24 GB   q4_0/q4_0    Q5_K_M                       24.1
#   P100 16 GB  q4_0/q4_0    IQ3_XXS                      15.7 of 16 (OOMs serving)
#   P100 16 GB  q4_0/q4_0    Q2_K_XL                      14.7 of 16
#
# On the P40, keys stay q8_0 -- they are the more sensitive half of the cache
# -- and Q4_K_XL is Unsloth's most accurate 4-bit. Q5_K_M would need q4_0 keys.
# On the P100, IQ3_XXS loaded, but its first request ran out of memory: the
# CUDA pool grows past the buffers reserved at startup, so a quant needs
# ~1 GiB spare, not just room to load. A smaller ubatch barely shrinks the
# 1.4 GiB compute buffer either.
#
# Speed: a P40 decodes ~15 tok/s (UD-Q4_K_S, q8_0 KV; 282 tok/s prompt
# processing). The P100 manages ~12 tok/s when cool, but thermally throttles
# at ~80 C, down to ~5.
#
# Both P40s together (llama-27b-2p40) run tensor parallel: -sm tensor splits
# every matmul across the two cards, so their bandwidth adds, with a P2P
# all-reduce after each layer. 48 GB holds Unsloth's best quant, UD-Q8_K_XL,
# at 262K, plus the MTP head. Measured, 262K context:
#
#   quant        KV     MTP     decode tok/s   prompt tok/s   VRAM per card
#   UD-Q4_K_XL   f16    no      22.0           387            (benchmark)
#   UD-Q8_K_XL   f16    no      15.3           355            23.1 of 24 GiB
#   UD-Q8_K_XL   q8_0   no      15.1           352            20.2
#   UD-Q8_K_XL   q8_0   n=2     30.1           321            21.9
#   UD-Q8_K_XL   q8_0   n=3     32.2           331            22.0   <- this
#   UD-Q8_K_XL   q8_0   n=4     32.7           334            22.1
#
# Decode is the total over six chat answers; prompt is one 4.4K-token prompt.
# MTP does not fit beside an f16 cache, and doubling decode is worth q8_0's
# near-lossless cache. n=4 matched n=3 but was slower on long prompts.
#
# What the second card buys, and what didn't work (UD-Q4_K_S, no MTP):
#
#   1 P40                                 14.7 tok/s
#   2 P40s, layer split                   14.7   cards take turns
#   2 P40s, tensor, copies via host       19.3
#   2 P40s, tensor, P2P                   ~22    (+16%; prompts +19%)
#   2 P40s + P100, tensor                 17.1   every extra card adds an
#   all four, tensor                      13.7   all-reduce hop over the host
#
# llama-27b-1m stretches the trained 262K positions 4x with YaRN, to 1,048,576
# tokens, on the same two P40s. At 1M the KV cache alone is 64 GiB at f16, 34
# at q8_0, 18 at q4_0, and attention over it needs a ~4.4 GiB compute buffer
# per card, so only a q4_0 cache fits, and no MTP (its own 1M cache doesn't).
# Measured:
#
#   quant        KV          ubatch   VRAM per card
#   UD-Q4_K_XL   q8_0/q4_0   128      does not fit
#   UD-Q4_K_XL   q4_0        256      22.0 of 24 GiB
#   UD-Q5_K_M    q4_0        256      23.0           <- this
#
# Decode is 20 tok/s on short chats. A 159K-token prompt processed at 140
# tok/s (19 minutes), decoded at 7 tok/s, and a code hidden 40% of the way in
# came back exactly. Both slow further with depth, so filling the full 1M
# takes hours. YaRN is static, so it can slightly dull short-context answers:
# use llama-27b-2p40 unless the context really needs to exceed 262K.
#
# P2P works only between P40s, and only since iommu=pt (see dandelion0.nix);
# the driver reports it unsupported for any pair with the P4000 (and did for
# the P100). Since the third P40 (2026-11-30) `nvidia-smi topo -p2p r` reports
# OK for all three pairs, CUDA2 sharing a root port with CUDA3; tensor
# parallel over three P40s hasn't been measured. llama.cpp's internal
# all-reduce and NCCL measured the same, so no NCCL.
#
# The quants used here:
#
#   cd /data/models/qwen3.8-27b
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/Qwen3.8-27B-GGUF Qwen3.8-27B-UD-Q4_K_XL.gguf \
#       Qwen3.8-27B-UD-Q2_K_XL.gguf Qwen3.8-27B-UD-Q8_K_XL.gguf Qwen3.8-27B-UD-Q5_K_M.gguf \
#       MTP/mtp-Qwen3.8-27B-Q4_0.gguf --local-dir .
#
# ── Qwen3.5-9B ───────────────────────────────────────────────────────────────
#
# On the P4000 (8 GB), the one card Strata leaves free. It is by hand since
# Qwen4-35B-A3B took the P4000 at boot (2026-12-16); starting it stops Qwen4
# but leaves Strata alone. Unsloth's UD-Q4_K_XL (6.0 GB), their most
# accurate 4-bit, as for the 27B. Like the 27B it is mostly Gated DeltaNet:
# 8 of its 32 layers keep a KV cache, so context is cheap. Measured
# 2026-11-16, every layer on the card, q8_0 KV, thinking off:
#
#   context   vision   VRAM used     decode tok/s      prompt tok/s
#                                    short / at ctx    at 90% of ctx
#   64K       no       6.8 of 8 GB   22-25 / 15        199 (50K tokens)
#   96K       no       7.5           25 / 13.5         166 (75K)   <- this
#   64K       yes      7.9-8.0       22 / 15.5         199 (50K)
#   128K      no       does not load: KV fits, the 0.7 GB compute buffer
#                      doesn't
#
# The vision tower (mmproj-F16, 0.9 GB) works -- it read an image's shapes and
# colours correctly -- but with an image in flight 64K left ~180 MB free, too
# little for the CUDA pool to grow into (the 27B's IQ3_XXS lesson). So no
# vision, and the context it would have cost.
#
#   cd /data/models/qwen3.5-9b
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/Qwen3.5-9B-GGUF Qwen3.5-9B-UD-Q4_K_XL.gguf --local-dir .
#
# ── Qwen4-35B-A3B ────────────────────────────────────────────────────────────
#
# The Qwen4 open model on 256 experts / 8 active (3B active), 40 layers, 1M
# native context. It runs on the P4000 (8 GB) alone, beside Strata on the
# P40s, and starts at boot since 2026-12-16: it replaced the 9B as the
# default P4000 model (the 9B is by hand now). UD-Q4_K_XL from
# Unsloth, 2 shards: a 24.7 GB main shard (experts kept in host RAM and the
# hot ones cached on the P4000 by llama.cpp's MoE cache) and an 11.5 GB
# IQ4_NL per-layer n-gram embedding (PLE) table. We instead use the full
# lossless BF16 table (40.96 GB) with --ple and --lazy-mode on: it is mapped
# from the NVMe and read on demand (pages touched stay file-backed page
# cache, not pinned memory). b13304's qwen4exp path is the same build as
# llama-dsv41 (llama-cpp-dsv41), so the Pascal patches apply.
#
#   cd /nvme/models/qwen4-35b-a3b
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/Qwen4-35B-A3B-GGUF --local-dir . \
#       --include 'UD-Q4_K_XL/*' 'engram/Qwen4-35B-A3B-engram-BF16.gguf_file'
#
# Measured 2026-12-16 (moe-cache 3000 MiB, ctx 32768, q8_0 KV, -ub 512
# -b 2048 -t 12, CUDA0 P4000):
#
#   load ~30 s with the main shard in page cache; VRAM 7.1 GiB with MTP
#   decode (sclient.py, six chats x 400 tok)  19.0 tok/s  (17.8-22.0) without
#   with built-in MTP n=2 (this unit)         20.7 tok/s  (acceptance 0.68-0.98)
#   prompt (fresh random words)               ~200 tok/s at 3.8K, ~180 at 15K
#
# Flags that matter: -lm none -lzm on puts the experts in pinned RAM and the
# PLE table on demand (--lazy-mode on is needed because -lm none otherwise
# turns AUTO lazy off on CUDA); -ot 'ffn_.*_exps\.=CPU' keeps experts off the
# 8 GB card; --moe-cache-mib 3000 fills the VRAM left by the 2.4 GiB dense
# weights and KV cache. Full measurements: dandelion0:/home/shamrock/qwen4-work/RESULTS.md.
#
# ── Inkling-2-Mini ───────────────────────────────────────────────────────────
#
# Thinking Machines' 26.4B looped MoE (3.4B active; 128 experts, 8 active; the
# middle 12 of its 24 layers run three times, so 48 layer visits a token). It
# fits one P40. From 2026-11-30 it had the third P40 to itself beside Strata
# on the other two, a second lane for agents; since 2026-12-01 Strata uses
# all three (strata-server.nix), and this unit runs only by hand, stopping
# Strata. Unsloth's UD-Q4_K_XL (17.6 GB).
#
# It needs a newer llama.cpp than the other units: inkling2_loop arrived in
# #32694, these files need b12611 or newer (#32704), and the model's attention
# bias reached the CUDA flash-attention kernels later still (#33063). So it
# runs its own build, llama-cpp-inkling below, and the rest stay on the
# release they were measured on until they are measured again.
#
# Measured 2026-11-30 on a P40 (b12864, flash attention, q8_0 KV):
#
#   one request          prompt 600 tok/s (500 at 8K deep, 406 at 24K, 263 at
#                        64K), decode 26-28 (21 at 64K)
#   Q3_K_XL / Q8_K_XL    the same / 15% slower: decode is bound by the many
#                        small kernels of 48 visits, not by bandwidth
#   batched decode       26 / 53 / 68 / 86 / 108 tok/s in all at 1/4/8/16/32
#                        slots (llama-batched-bench, 1K prompts)
#   coding agents        4 at once: 17.6 output tok/s in all, 88 s a turn
#                        (median); 8 at once: 19.0, 172 s. Agent turns are
#                        mostly prompt reading, so 4 slots fill the card.
#
# KV is cheap: 8 of the 48 visits attend globally (32 KiB a token at f16),
# the other 40 over a 1024-token window. But each slot keeps its own window
# cache, ~130 MiB at q8_0, so slots cost memory whatever their context. 4 x
# 64K holds 22.8 GB of the card with the weights.
#
# Also tried, and left out: both P40s as one (-sm tensor isn't implemented
# for inkling2_loop; layer split decoded 19 tok/s, below one card), DSpark
# drafting (+42% greedy on code, -10% at the recommended temperature 1.0),
# and Strata's strata-inkling engine (only its SQ-10 pack has fast Pascal
# kernels: 250 tok/s prompts at 92% top-1 agreement; SQ-15/20 and GGUFs read
# prompts at ~25 tok/s). Recommended sampling is temperature 1.0 with no
# truncation, which the unit sets as the default; the model's lowest
# reasoning effort still reasons a little, so clients should cap tokens.
#
#   cd /data/models/inkling-2-mini
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/Inkling-2-Mini-GGUF \
#       Mainline_Support/Inkling-2-Mini-UD-Q4_K_XL.gguf_file --local-dir .
#   mv Mainline_Support/Inkling-2-Mini-UD-Q4_K_XL.gguf_file Inkling-2-Mini-UD-Q4_K_XL.gguf
#
# (Mainline_Support holds the inkling2_loop layout mainline llama.cpp reads;
# the repository's .gguf_file names are Unsloth's, to keep the layouts apart.)
{ secrets, ... }:
{
  den.aspects.llama-server = {
    nixos =
      {
        config,
        pkgs,
        lib,
        utils,
        ...
      }:
      let
        flashNext = "/nvme/models/qwen3.8-flash-next";
        q27b = "/data/models/qwen3.8-27b";
        q9b = "/data/models/qwen3.5-9b";
        dsv41 = "/nvme/models/deepseek-v4.1-flash-1214";
        qwen4 = "/nvme/models/qwen4-35b-a3b";
        inkling = "/data/models/inkling-2-mini";

        # qwen4exp needs llama.cpp b10660 or newer; nixpkgs has b9190. Pinned
        # to v0.8.0 (b11960), the release benchmarked here.
        #
        # Peer access stays off unless a unit sets GGML_CUDA_P2P. It is only
        # trustworthy between P40s, and only with iommu=pt: in translated
        # mode, peer copies corrupted data or hung.
        llama-cpp = pkgs.llama-cpp.overrideAttrs (old: rec {
          version = "11960";
          src = pkgs.fetchFromGitHub {
            owner = "ggml-org";
            repo = "llama.cpp";
            tag = "b${version}";
            hash = "sha256-QSN6nHQX5VpLAKL+I2zELmXpur77e6JGGD3va88sbAE=";
            # The build stamps the commit into the binary, as nixpkgs' own
            # derivation does.
            leaveDotGit = true;
            postFetch = ''
              git -C "$out" rev-parse --short HEAD > $out/COMMIT
              find "$out" -name .git -print0 | xargs -0 rm -rf
            '';
          };
          npmDepsHash = "sha256-XLtEZsSFdk+2SyfXzBp8HQ2e27PQPpDCn1YjePU1/9w=";
          npmDeps = pkgs.fetchNpmDeps {
            name = "llama-cpp-${version}-npm-deps";
            inherit src;
            preBuild = "pushd tools/ui";
            hash = npmDepsHash;
          };
          cmakeFlags = old.cmakeFlags ++ [
            # Flash attention for every K/V type pair, so the KV cache can mix
            # types (q8_0 keys, q4_0 values). Without it only matched pairs
            # are compiled.
            (lib.cmakeBool "GGML_CUDA_FA_ALL_QUANTS" true)
          ];
        });

        # Inkling-2-Mini's build (header): b12864, the release benchmarked.
        # Upstream has since moved the chat app to ui/, built with its own
        # tooling, which nixpkgs' npm hooks don't know; the servers sit
        # behind LiteLLM and need no chat app, so it is left out. The CUDA
        # backend now includes nvml.h.
        llama-cpp-inkling = pkgs.llama-cpp.overrideAttrs (old: rec {
          version = "12864";
          src = pkgs.fetchFromGitHub {
            owner = "ggml-org";
            repo = "llama.cpp";
            tag = "b${version}";
            hash = "sha256-PBdHsVRZXRj8cm06NCbTGn+LgxhKNCYNVGcA3GAMQKg=";
            leaveDotGit = true;
            postFetch = ''
              git -C "$out" rev-parse --short HEAD > $out/COMMIT
              find "$out" -name .git -print0 | xargs -0 rm -rf
            '';
          };
          nativeBuildInputs = lib.filter (
            p: p != pkgs.nodejs && p != pkgs.npmHooks.npmConfigHook
          ) old.nativeBuildInputs;
          buildInputs = old.buildInputs ++ [ pkgs.cudaPackages.cuda_nvml_dev ];
          npmDeps = null;
          preConfigure = ''
            prependToVar cmakeFlags "-DLLAMA_BUILD_COMMIT:STRING=$(cat COMMIT)"
          '';
          cmakeFlags = old.cmakeFlags ++ [
            (lib.cmakeBool "GGML_CUDA_FA_ALL_QUANTS" true)
            (lib.cmakeBool "LLAMA_BUILD_UI" false)
            # Otherwise it downloads a prebuilt chat app during the build.
            (lib.cmakeBool "LLAMA_USE_PREBUILT_UI" false)
          ];
        });

        # DeepSeek-V4.1-Flash-1214's build (header): b13304, the release
        # benchmarked, with the patches in llama-cpp-pascal/, built like
        # llama-cpp-inkling. nixpkgs builds the CPU backend without AVX2, which
        # leaves anything the CPU computes on scalar kernels; the 2920X (Zen+)
        # has AVX2, FMA, F16C and BMI2.
        llama-cpp-dsv41 = llama-cpp-inkling.overrideAttrs (old: rec {
          version = "13304";
          src = pkgs.fetchFromGitHub {
            owner = "ggml-org";
            repo = "llama.cpp";
            tag = "b${version}";
            hash = "sha256-bZHW/uCfnoaWFWYPIuWWEM3q8RN4aiRLUN7awhHprOw=";
            leaveDotGit = true;
            postFetch = ''
              git -C "$out" rev-parse --short HEAD > $out/COMMIT
              find "$out" -name .git -print0 | xargs -0 rm -rf
            '';
          };
          patches = (old.patches or [ ]) ++ lib.filesystem.listFilesRecursive ./llama-cpp-pascal;
          cmakeFlags = old.cmakeFlags ++ [
            (lib.cmakeBool "GGML_AVX" true)
            (lib.cmakeBool "GGML_AVX2" true)
            (lib.cmakeBool "GGML_FMA" true)
            (lib.cmakeBool "GGML_F16C" true)
            (lib.cmakeBool "GGML_BMI2" true)
          ];
        });

        # The port Strata holds from boot, which the big by-hand units take
        # over when started. Others bring their own.
        sharedPort = 8081;

        # The key LiteLLM presents as `Authorization: Bearer <key>`. Read by
        # systemd, not by the DynamicUser service, and handed over as a
        # credential -- so the secret itself can stay root-only.
        apiKey = config.sops.secrets."llama-server/api-key".path;

        # The units this one conflicts with: the llama units that share its
        # port or any of its cards, and Strata if it is on Strata's port.
        # Conflicts= works both ways, so Strata need not list these.
        conflictsOf =
          name: server:
          let
            clashes =
              other:
              other.port or sharedPort == server.port or sharedPort
              || lib.intersectLists other.devices server.devices != [ ];
            llamas = lib.attrNames (lib.filterAttrs (n: other: n != name && clashes other) servers);
            stratas = lib.filter (lib.hasPrefix "strata-") (builtins.attrNames config.systemd.services);
          in
          map (n: "llama-${n}.service") llamas
          ++ lib.optionals (server.port or sharedPort == sharedPort) (map (n: "${n}.service") stratas);

        # One llama-server unit. The body is nixpkgs' services.llama-cpp,
        # which runs a single instance and always starts it at boot; these
        # start at boot only if they say so.
        mkServer =
          conflicts:
          {
            # CUDA device indices in PCI bus order, as nvidia-smi numbers them.
            # Inside the unit they are renumbered from CUDA0.
            devices,
            models,
            model,
            alias,
            flags,
            environment ? { },
            port ? sharedPort,
            autostart ? false,
            # Slots served at once; they split --ctx-size between them.
            parallel ? 1,
            package ? llama-cpp,
          }:
          {
            description = "llama.cpp server: ${alias}";
            after = [ "network.target" ];
            wantedBy = lib.optionals autostart [ "multi-user.target" ];
            inherit conflicts;

            environment = {
              CUDA_DEVICE_ORDER = "PCI_BUS_ID";
              CUDA_VISIBLE_DEVICES = lib.concatMapStringsSep "," toString devices;
              LLAMA_CACHE = "/var/cache/llama-cpp";
            }
            // environment;

            # /data is nofail; without the disk there is nothing to serve.
            unitConfig.RequiresMountsFor = [ models ];

            serviceConfig = {
              Type = "idle";
              KillSignal = "SIGINT";
              # %d is the unit's credentials directory. It stays outside
              # escapeSystemdExecArgs, which would double the % and pass it
              # through literally.
              ExecStart = "${package}/bin/llama-server ${
                utils.escapeSystemdExecArgs (
                  [
                    # Localhost: clients come in through LiteLLM.
                    "--host"
                    "127.0.0.1"
                    "--port"
                    (toString port)
                    "--model"
                    model
                    # The name clients see in /v1/models and pass as `model`;
                    # otherwise it is the file's full path.
                    "--alias"
                    alias
                    # Prometheus /metrics on the same port, still behind the
                    # API key (monitoring-dandelion0.nix scrapes the default
                    # Qwen4 unit on 8084).
                    "--metrics"
                    "--flash-attn"
                    "on"
                    # One slot gets the whole context unless a unit asks for
                    # more; parallel slots split it.
                    "--parallel"
                    (toString parallel)
                  ]
                  ++ flags
                )
              } --api-key-file %d/api-key";
              LoadCredential = [ "api-key:${apiKey}" ];

              # A failed start costs a long load, so retry, but well spaced.
              Restart = "on-failure";
              RestartSec = 30;

              # Only three of the four memory channels work, and they are
              # uneven across the two NUMA nodes (one channel on node 0, two on
              # node 1). Spread host-side buffers over both.
              NUMAPolicy = "interleave";
              NUMAMask = "all";

              StateDirectory = "llama-cpp";
              CacheDirectory = "llama-cpp";
              WorkingDirectory = "/var/lib/llama-cpp";

              # for GPU acceleration
              PrivateDevices = false;

              # hardening, as nixpkgs' module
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
              ProtectProc = "invisible";
              ProtectHostname = true;
              ProcSubset = "pid";
            };
          };

        # Every layer on the card, at the full native context. --fit off: if
        # it does not fit, fail rather than quietly spill to the CPU.
        q27bFlags = cacheK: cacheV: [
          "--gpu-layers"
          "all"
          "--fit"
          "off"
          "--ctx-size"
          "262144"
          "--cache-type-k"
          cacheK
          "--cache-type-v"
          cacheV
        ];

        # Tensor parallel across the two P40s, with peer copies between them.
        twoP40 = {
          devices = [
            1
            3
          ];
          environment = {
            # Peer access between the two P40s, for the per-layer all-reduce.
            GGML_CUDA_P2P = "1";
            # llama.cpp's own all-reduce; it is not built with NCCL.
            GGML_CUDA_ALLREDUCE = "internal";
          };
        };

        # Each becomes systemd unit llama-<name>.
        servers = {
          # By hand; llama-qwen4-35b-p4000 holds the P4000 at boot.
          "9b-p4000" = {
            devices = [ 0 ];
            port = 8082;
            models = q9b;
            model = "${q9b}/Qwen3.5-9B-UD-Q4_K_XL.gguf";
            alias = "Qwen3.5-9B-UD-Q4_K_XL";
            flags = [
              "--gpu-layers"
              "all"
              "--fit"
              "off"
              "--ctx-size"
              "98304"
              "--cache-type-k"
              "q8_0"
              "--cache-type-v"
              "q8_0"
            ];
          };

          # The P4000 from boot, beside Strata on the P40s. Header.
          qwen4-35b-p4000 = {
            devices = [ 0 ];
            port = 8084;
            autostart = true;
            package = llama-cpp-dsv41;
            models = qwen4;
            model = "${qwen4}/UD-Q4_K_XL/Qwen4-35B-A3B-UD-Q4_K_XL-00001-of-00002.gguf";
            alias = "Qwen4-35B-A3B-UD-Q4_K_XL";
            environment.GGML_CUDA_GRAPHS_PRE_VOLTA = "1";
            flags = [
              "--ple"
              "${qwen4}/engram/Qwen4-35B-A3B-engram-BF16.gguf_file"
              "--gpu-layers"
              "all"
              "--fit"
              "off"
              "--load-mode"
              "none"
              "--lazy-mode"
              "on"
              "--ctx-size"
              "32768"
              "--cache-type-k"
              "q8_0"
              "--cache-type-v"
              "q8_0"
              "--override-tensor"
              "ffn_.*_exps\\.=CPU"
              "--moe-cache-mib"
              "3000"
              "--ubatch-size"
              "512"
              "--batch-size"
              "2048"
              "--threads"
              "12"
              "--no-webui"
              # Built-in MTP layer in the main shard; ~9% faster decode.
              "--spec-type"
              "draft-mtp"
              "--spec-draft-n-max"
              "2"
            ];
          };

          # The third P40; by hand, as Strata holds it (header).
          inkling-p40 = {
            devices = [ 2 ];
            port = 8083;
            package = llama-cpp-inkling;
            models = inkling;
            model = "${inkling}/Inkling-2-Mini-UD-Q4_K_XL.gguf";
            alias = "Inkling-2-Mini-UD-Q4_K_XL";
            # Four agents fill the card; each gets 64K.
            parallel = 4;
            flags = [
              "--gpu-layers"
              "all"
              "--fit"
              "off"
              "--ctx-size"
              "262144"
              "--cache-type-k"
              "q8_0"
              "--cache-type-v"
              "q8_0"
              "--no-webui"
              # The model's recommended sampling, for requests that set none.
              "--temp"
              "1.0"
              "--top-p"
              "1.0"
              "--top-k"
              "0"
              "--min-p"
              "0.0"
            ];
          };

          flash-next = {
            devices = [
              0
              1
              2
              3
            ];
            models = flashNext;
            model = "${flashNext}/UD-IQ4_XS/Qwen3.8-Flash-Next-UD-IQ4_XS-00001-of-00003.gguf";
            alias = "Qwen3.8-Flash-Next-UD-IQ4_XS";
            flags = [
              "--load-mode"
              "none"
              "--lazy-mode"
              "off"
              "--fit"
              "on"
              "--fit-target"
              "256"
              "--ctx-size"
              "163840"
              "--cache-type-k"
              "q8_0"
              "--cache-type-v"
              "q8_0"
              # One NUMA node's worth of cores; more did not help.
              "--threads"
              "6"
              "--model-draft"
              "${flashNext}/mtp-Qwen3.8-Flash-Next-Q8_0.gguf"
              "--spec-type"
              "draft-mtp"
              "--spec-draft-n-max"
              "2"
              "--device-draft"
              "CUDA3"
            ];
          };

          "27b-p40" = {
            devices = [ 3 ];
            models = q27b;
            model = "${q27b}/Qwen3.8-27B-UD-Q4_K_XL.gguf";
            alias = "Qwen3.8-27B-UD-Q4_K_XL";
            flags = q27bFlags "q8_0" "q4_0";
          };

          "27b-2p40" = twoP40 // {
            models = q27b;
            model = "${q27b}/Qwen3.8-27B-UD-Q8_K_XL.gguf";
            alias = "Qwen3.8-27B-UD-Q8_K_XL";
            flags = q27bFlags "q8_0" "q8_0" ++ [
              "--split-mode"
              "tensor"
              "--model-draft"
              "${q27b}/MTP/mtp-Qwen3.8-27B-Q4_0.gguf"
              "--spec-type"
              "draft-mtp"
              "--spec-draft-n-max"
              "3"
            ];
          };

          # All four cards, the P4000 for the draft (header). By hand.
          dsv41 = {
            devices = [
              0
              1
              2
              3
            ];
            package = llama-cpp-dsv41;
            models = dsv41;
            model = "${dsv41}/UD-IQ1_M/DeepSeek-V4.1-Flash-1214-UD-IQ1_M-00001-of-00005.gguf";
            alias = "DeepSeek-V4.1-Flash-1214-UD-IQ1_M";
            environment = {
              # The MoE cache budget per --device: none on the x8 card.
              LLAMA_MOE_CACHE_SPLIT = "1.1,0,1";
              # Patch 0005; ~4% faster decode.
              GGML_CUDA_GRAPHS_PRE_VOLTA = "1";
            };
            flags = [
              "--ple"
              "${dsv41}/UD-IQ2_XXS/DeepSeek-V4.1-Flash-1214-UD-IQ2_XXS-00006-of-00006.gguf"
              "--device"
              "CUDA1,CUDA2,CUDA3"
              "--gpu-layers"
              "all"
              "--fit"
              "off"
              "--load-mode"
              "none"
              "--lazy-mode"
              "on"
              "--ctx-size"
              "131072"
              # Layers 0-12, 13-19 and 20-39 (header).
              "--tensor-split"
              "13,6,21"
              "--override-tensor"
              "blk\\.(1[3-9])\\.ffn_.*_exps\\.=CUDA2,ffn_.*_exps\\.=CPU"
              "--moe-cache-mib"
              "34600"
              "--ubatch-size"
              "2048"
              "--batch-size"
              "2048"
              "--no-webui"
              "--model-draft"
              "${dsv41}/dspark-DeepSeek-V4.1-Flash-1214-Q8_0-expsQ3K.gguf"
              "--spec-type"
              "draft-dspark"
              "--device-draft"
              "CUDA0"
              "--gpu-layers-draft"
              "all"
              # The draft also reserves prompt buffers on CUDA3 (it reads the
              # target's output layer); a 2048 ubatch does not fit there.
              "--spec-draft-n-ubatch"
              "512"
            ];
          };

          "27b-1m" = twoP40 // {
            models = q27b;
            model = "${q27b}/Qwen3.8-27B-UD-Q5_K_M.gguf";
            alias = "Qwen3.8-27B-UD-Q5_K_M-1M";
            flags = [
              "--gpu-layers"
              "all"
              "--fit"
              "off"
              "--split-mode"
              "tensor"
              # YaRN stretches the 262K positions it was trained on 4x.
              "--ctx-size"
              "1048576"
              "--rope-scaling"
              "yarn"
              "--rope-scale"
              "4"
              "--yarn-orig-ctx"
              "262144"
              "--cache-type-k"
              "q4_0"
              "--cache-type-v"
              "q4_0"
              # Attention over a 1M cache needs a larger compute buffer; a
              # smaller ubatch shrinks it enough to fit.
              "--ubatch-size"
              "256"
            ];
          };
        };
      in
      {
        # The CLI tools too (llama-bench, llama-fit-params, ...), from the same
        # build the services run.
        environment.systemPackages = [ llama-cpp ];
        # (llama-cpp-inkling's tools aren't on the PATH: the two builds'
        # binaries share names. Run them from the unit's store path.)

        systemd.services = lib.mapAttrs' (
          name: server: lib.nameValuePair "llama-${name}" (mkServer (conflictsOf name server) server)
        ) servers;

        sops.secrets."llama-server/api-key".sopsFile = secrets + "/hosts/dandelion0.yaml";

        # Each model on LiteLLM's list (llm-gateway.nix), by its alias. A
        # model whose unit is stopped stays listed; requests for it fail.
        services.litellm.settings.model_list = lib.mapAttrsToList (_: server: {
          model_name = server.alias;
          litellm_params = {
            model = "openai/${server.alias}";
            api_base = "http://127.0.0.1:${toString (server.port or sharedPort)}/v1";
            api_key = "os.environ/BACKEND_API_KEY";
            # Forward OpenAI reasoning_effort through LiteLLM to llama-server.
            allowed_openai_params = [ "reasoning_effort" ];
          };
        }) servers;
      };
  };
}
