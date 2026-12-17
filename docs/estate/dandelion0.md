# dandelion0: rack GPU node

Threadripper 2920X on an MSI X399 Gaming Pro Carbon AC, with 128 GB of DDR4.
GPUs: Quadro P4000 and 3× Tesla P40, all Pascal (the third P40 replaced a
Tesla P100 on 2026-11-30). The NVIDIA
driver is pinned to `legacy_580` and CUDA to 12.x, the last versions that
support Pascal. Root is an SSD. `/data` is a 2 TB SMR HDD (ST2000DM008) for
models that can be downloaded again; it isn't backed up. Its onboard NIC is on
`shamrock-internet` (10.30.0.10). A NanoKVM is attached by USB, and its gadget
NICs are deliberately left unmanaged.

Hardware facts that aren't obvious from the config:

- **Only 3 of 4 memory channels work.** The board was salvaged and the socket
  repaired; channel B is dead for good. Never suggest moving DIMMs into it.
  NUMA node 1 has more bandwidth, so pin bandwidth-heavy CPU work there.
- **P40 power brake:** the board asserts PCIe pin B30 (PWRBRK#), and all three
  P40s have Kapton tape over it. If P40 performance drops to about ¼, check
  `clocks_event_reasons` for 0x80 and check the tape. `nvidia-smi` clock
  readings hide this. The `GPUPowerBrake` alert watches for it
  (`modules/aspects/monitoring-dandelion0.nix`).
- **GPU P2P** works only between the P40s (all three pairs report OK), and
  only with `iommu=pt` (set in `dandelion0.nix`). Units opt in with `GGML_CUDA_P2P=1`. If `iommu=pt` is ever
  removed, P2P corrupts data or hangs.
- **The third P40 (CUDA2, `42:00.0`; `41:00.0` before the NVMe went in on
  2026-12-15) sits in an x8 slot** (6.7 GB/s measured, against 13.2 for the
  others) and shares a root port with CUDA3. The P4000 (`0a:00.0`) links at
  x8 too. CUDA0/CUDA1 hang off NUMA node 0, CUDA2/CUDA3 and the NVMe off node 1. Its ECC is
  off, like the others'; a P40 with ECC on shows 23040 MiB instead of 24576.
- llama.cpp on `/data` (SMR): use `-lzm off -lm none`.
- **`/nvme`** is a 1 TB NVMe (`41:00.0`, Gen3 x4, ~312K random reads/s) for
  models read at random and large files that were slow to load from the SMR
  HDD: the experts and Engram table of DeepSeek-V4.1 (`llama-dsv41`), the
  active Qwen3.8-Flash-Next quant and MTP head (moved 2026-12-16), Strata's
  pack and MTP state, and Qwen4-35B-A3B (UD-Q4_K_XL plus its 40.96 GB BF16
  engram table). The older copies on `/data` are kept until space is needed.
  Mounted by label `models-nvme`, not managed by disko.

## Hazards

- **Inference units on dandelion0 conflict.** Starting a by-hand llama unit
  on 8081, or llama-dsv41 (all four cards), or llama-inkling-p40, stops
  Strata; dsv41 and flash-next also stop the P4000's Qwen4, and llama-9b-p4000
  stops Qwen4 only. They may be in use. A switch that changes
  strata-flash-next restarts it: ~2.5 minutes to reload off the NVMe (4-9
  off the HDD).
