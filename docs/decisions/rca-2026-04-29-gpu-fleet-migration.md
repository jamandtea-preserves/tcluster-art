# Lessons: Moving Pools to a New GPU Generation

> **About this record.** People and AI coding agents wrote this incident write-up together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. The ComfyUI image uses the cu130 PyTorch wheels, and the pools ran under the `optimized` policy, with the fp8 pool's declared VRAM raised above its measured peak so that both pools landed on the 96 GB GPU. On 2026-06-18 the production pool policy was set to `none` and all pools were drained (d3d8889).

- **Window:** 2026-04-29 about 17:00 UTC to 2026-04-30 about 02:00 UTC.
- **Severity (as recorded):** P2. Production playtest capability degraded for about 8 hours; no data loss.

## Context

In April 2026 the GPU type that the bf16 image-edit pool relied on (H100 80GB) stopped being available to the cluster. The pools moved to a newer GPU, a 96 GB RTX PRO 6000 (Blackwell, `sm_120`). Over about eight hours this exposed several separate problems. The evaluation harness (`evals/`) supplied the test load throughout.

## What happened

1. **No capacity, despite a passing dry-run.** Requests for the needed instance type failed for lack of capacity, while a dry-run launch request reported success.
2. **The fp8 pool OOMed on 40 GB cards.** With `--highvram`, CLIP, the fp8 UNet and a ControlNet took about 31 GB, leaving about 9 GB. ControlNet plus LoRA workflows OOMed during inference, and ComfyUI fell into an OOM, unload-all, reload loop (12 OOMs in 17 minutes). 12 of 27 evaluation cells failed. Workflows without ControlNet were fine.
3. **Moving that pool to a 48 GB card still OOMed**, this time while applying LoRA weights across hundreds of transformer blocks. The VRAM budget in [017](017-pool-strategy-improvements.md) had counted model sizes and not the LoRA patching.
4. **One pool for both models was worse, even on a 96 GB card.** About 73 GB of models fit on paper, but switching between a 19 GB and a 39 GB UNet fragmented PyTorch's CUDA allocator. Cross-checkpoint requests took 90-250 s.
5. **Two pools, each on its own 96 GB GPU, worked.** 24 of 27 cells passed with a normal pattern of one slow first call followed by fast calls.
6. **The last three failures were a missing CUDA kernel.** `torchvision` from the `cu129` wheel index has no `sm_120` kernels for `deform_conv2d`, which a background-removal node (BiRefNet) uses. Core PyTorch had them. The same versions from the `cu130` index do, and they also run on `sm_80`, `sm_89` and `sm_90`.

## Lessons

- **`peak_vram_mib` does two jobs.** It guarantees memory, and through the VRAM-range node affinity it also steers a pool to a GPU tier. Sometimes the steering value has to be higher than the measured peak. Say so in `peak_vram_notes`.
- **Under `--highvram`, model size is necessary but not sufficient.** Budget 50-100% above the sum of model sizes for LoRA patching, activations, allocator overhead and the CUDA context.
- **Do not co-locate large checkpoints just because they fit.** Allocator fragmentation can cost more than reloading. One pool per base checkpoint (the `optimized` policy) is the safe default.
- **A dry-run is not a capacity check.** Only a real launch proves that GPU capacity exists.
- **Check every compiled extension on a new GPU architecture**, not just core PyTorch. Pick the wheel index (`cu130` here) that covers every architecture in the fleet.
- **Use the label value the node reports.** `nvidia.com/gpu.memory` read 97,887 MiB on the new GPU, not the marketing figure. Range affinity has to use what the GPU Operator actually reports.

## What changed in the code

- `containers/comfyui/Containerfile` installs `torch` and `torchvision` from the `cu130` index.
- The pool policy returned to `optimized`, and the `.meta.json` notes of the workflows we ran recorded why each `peak_vram_mib` value was what it was. Those workflows are not in this release. The example `.meta.json` files in `dispatcher/workflows/` carry new estimates from published file sizes (`peak_vram_source: estimate-pending-measurement`), not measured or steering values, and their headroom is smaller than the 50-100% this write-up recommends. Measure on your own cluster and replace them.
- A temporary hardcoded toleration that let pool pods onto preemptible nodes (added during an earlier capacity gap) is no longer a code constant in this release. Whether pool pods tolerate preemptible nodes is a deployment choice; see `docs/deploying.md`.

## Action items (as recorded on 2026-04-30)

| Item | Status | Notes |
|---|---|---|
| Deploy the cu130 container image | Pending | Fixes BiRefNet on the new GPU |
| Bump critical pool replicas to 2 | Done | Validates multi-pod dispatcher features |
| Scale the on-demand L40S node group to 0 | Done | Kept for future use |
| Replace the temporary preemptible-node toleration with a proper feature | Open | It was then the gate for spot pool pod scheduling |
| Re-run the evals for 27/27 after the cu130 deploy | Pending | |
| Update 017 with the LoRA patching VRAM findings | Open | The budget calculation needs revision |
| Consider an H100 capacity block from May 2 | Open | |

The table was not updated after 2026-04-30. The `Containerfile` at the snapshot uses the cu130 index (see "What changed in the code"); no later record says whether the eval re-run or the 017 update happened.
