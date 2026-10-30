# llama-server on dandelion0: Qwen3.8-Flash-Next with a 160K-token context and
# multi-token-prediction speculative decoding, served as an OpenAI-compatible
# API on loopback.
#
# Reached over SSH rather than the network. llama-server has no authentication
# of its own, and dandelion0 opens nothing in its firewall, so the way in is a
# forward through the existing SSH path:
#
#   ssh -N -L 8080:127.0.0.1:8080 dandelion0     # then http://localhost:8080
#
# ── The model ────────────────────────────────────────────────────────────────
#
# Unsloth's UD-IQ4_XS GGUF (94 GB). It is the 4-bit quant whose weights fit the
# four cards' 72 GB of VRAM: the 28.8 GB n-gram/PLE table stays in host RAM,
# where it is only gathered from, and everything else goes to the GPUs.
# UD-Q4_K_XL is closer to BF16, but its experts are 77 GB, so 15 GB of them
# spill to DDR4 and decoding drops from ~12 to ~9 tok/s.
#
# Alongside it is Unsloth's MTP head, a speculative draft. The main GGUF does
# not carry the MTP layer, so it is a separate 4 GB file.
#
# The files are not in the Nix store -- ~98 GB of re-downloadable weights
# belong on the bulk disk. Fetched once by hand:
#
#   cd /data/models/qwen3.8-flash-next
#   nix shell nixpkgs#python3Packages.huggingface-hub nixpkgs#python3Packages.hf-xet -c \
#     hf download unsloth/Qwen3.8-Flash-Next-GGUF \
#       --include "UD-IQ4_XS/*" "mtp-Qwen3.8-Flash-Next-Q8_0.gguf" --local-dir .
#
# ── Context size: a VRAM trade against MTP ───────────────────────────────────
#
# The KV cache, the MTP head and the expert weights all compete for the same
# 72 GB. Measured, with a q8_0 KV cache:
#
#   context        MTP   where weights live                decode tok/s
#   131,072 (128K) yes   all on the GPUs                   13-17
#   163,840 (160K) yes   ~0.85 GB of experts in host RAM   12-17   <- this
#   262,144 (262K) yes   several GB in host RAM            8-11
#   262,144 (262K) no    a few layers in host RAM          9
#
# 160K is the largest of these that keeps MTP's speed: its small spill did not
# measurably slow decoding. At the full native 262K, MTP no longer pays off:
# its draft has to ingest every prompt too, which made prompt processing ~40%
# slower. So the choice is MTP up to ~160K, or 262K without it.
#
# ── Flags that are load-bearing ──────────────────────────────────────────────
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
#   -ctk/-ctv q8_0      Halves the KV cache, leaving room for more context.
#
# ── Expect ───────────────────────────────────────────────────────────────────
#
# Loading takes 10-15 minutes (98 GB off the HDD); the API answers 503 until
# then. Decoding is bound by the ~6,500 small kernels per token, not bandwidth.
# Without MTP that is ~12 tok/s near empty context; MTP lifts it to 12-17
# depending on how predictable the text is. Both slow as the context fills.
#
# Prompt processing runs at about 130 tok/s near empty context and 66 at 32K,
# so actually filling the whole context takes an hour or more, not minutes.
{ den, ... }:
{
  den.aspects.llama-server = {
    nixos =
      { config, pkgs, lib, ... }:
      let
        models = "/data/models/qwen3.8-flash-next";

        # qwen4exp needs llama.cpp b10660 or newer; nixpkgs has b9190. Pinned
        # to v0.8.0 (b11960), the release benchmarked here.
        #
        # NO_PEER_COPY: GPU-to-GPU copies are broken on this board. With the
        # AMD IOMMU in translated mode they corrupt data or hang
        # (nvbandwidth, with AMD-Vi IO_PAGE_FAULTs in dmesg), so llama.cpp must
        # not enable peer access. Copies bounce through host memory instead.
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
          cmakeFlags = old.cmakeFlags ++ [ (lib.cmakeBool "GGML_CUDA_NO_PEER_COPY" true) ];
        });
      in
      {
        # The CLI tools too (llama-bench, llama-fit-params, ...), from the same
        # build the service runs.
        environment.systemPackages = [ llama-cpp ];

        services.llama-cpp = {
          enable = true;
          package = llama-cpp;
          host = "127.0.0.1";
          port = 8080;
          model = "${models}/UD-IQ4_XS/Qwen3.8-Flash-Next-UD-IQ4_XS-00001-of-00003.gguf";
          extraFlags = [
            # The name clients see in /v1/models and pass as `model`;
            # otherwise it is the first shard's full path.
            "--alias" "Qwen3.8-Flash-Next-UD-IQ4_XS"
            "--load-mode" "none"
            "--lazy-mode" "off"
            "--flash-attn" "on"
            "--fit" "on"
            "--fit-target" "256"
            "--ctx-size" "163840"
            "--cache-type-k" "q8_0"
            "--cache-type-v" "q8_0"
            # One slot gets the whole context; parallel slots would split it.
            "--parallel" "1"
            # One NUMA node's worth of cores; more did not help.
            "--threads" "6"
            "--model-draft" "${models}/mtp-Qwen3.8-Flash-Next-Q8_0.gguf"
            "--spec-type" "draft-mtp"
            "--spec-draft-n-max" "3"
            "--device-draft" "CUDA3"
          ];
        };

        systemd.services.llama-cpp = {
          # PCI bus order, so that device numbering matches nvidia-smi rather
          # than CUDA's fastest-first guess.
          environment.CUDA_DEVICE_ORDER = "PCI_BUS_ID";

          # /data is nofail; without the disk there is nothing to serve.
          unitConfig.RequiresMountsFor = [ models ];

          serviceConfig = {
            # Only three of the four memory channels work, and they are uneven
            # across the two NUMA nodes (one channel on node 0, two on node 1).
            # The ~30 GB the server keeps in host RAM does not fit node 1's
            # share alongside everything else, so spread it over both.
            NUMAPolicy = "interleave";
            NUMAMask = "all";

            # A failed start costs a 10-minute load, so retry promptly rather
            # than after the module's 5 minutes.
            RestartSec = lib.mkForce 30;
          };
        };
      };
  };
}
