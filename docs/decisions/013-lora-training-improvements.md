# 013: LoRA Trainer Fixes and Improvement Backlog

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Designed, not built. The bug fixes in the first table landed. From the backlog, only Qwen sample generation and a timeout on the multi-GPU dataset-ready wait were built; the rest is open.

## Context

The trainer from [008](008-library-use-trainer-refactor.md) worked end to end, but early style-LoRA runs either learned nothing or destroyed content. A round of experiments and a code review turned up several real bugs and a backlog. The priority order was **quality, then speed, then iteration speed, then new techniques, then flexibility**.

## Bugs found and fixed

| Bug | Symptom | Fix |
|---|---|---|
| Latents kept in float32 instead of the weight dtype | The model learned colour tints, not style | Cast latents to bf16 (the weight dtype), as the `diffusers` reference does |
| `lora_alpha=1` with rank 16 | LoRA 16x too strong at inference, because ComfyUI applies no alpha scaling | Keep `alpha = rank` |
| 8-bit AdamW (bitsandbytes) on H100 (SM90) | Illegal-address crash on the first backward pass | Standard AdamW by default; 8-bit only for the NF4-quantized Qwen path |
| Captioner run in "character" mode for a style dataset | Captions described content, not technique | Resolve `training_type` from the dataset metadata |
| No checkpoint pruning | Long runs filled the disk (about 24 GB per checkpoint) | Prune local checkpoints after upload to S3 and keep the last two |
| Eval inputs not forwarded to the dispatcher | Image-conditioned evals silently reused a stale input on the pod | Forward input artifacts with every job |

## Lessons from the tuning runs

- **Bare trigger-word captions overfit.** With every caption set to just `mystyle`, the LoRA learns "mystyle = this whole picture" and fights long, detailed prompts. Captions that describe the content let the trigger carry only the style.
- **Learning rate has a cliff.** With rank 16, alpha = rank and AdamW, rates around 4e-3 collapsed the model to noise and 2e-3 produced style washes with no content. 1e-4 to 5e-4 preserved content. After the dtype fix, about 3e-4 at rank 64 for 500 steps gave the first "acceptable" result: actual illustrated style, flat colours, stylized figures. A LoRA the art team trained with ai-toolkit was still better than all of ours.
- **Higher rank strengthens style** (64 > 32 > 16 in these runs). Logit-normal ("sigmoid") timestep sampling did not dramatically outperform the runs without it; it is now the default. The art team's LoRA was still ahead.
- **Where it stood at the last sweep.** In a 350-cell comparison (346 completed), our best LoRA was still behind the art team's ai-toolkit LoRA, and the reference LoRA from KREA, a hosted training service, remained the quality target. Text-to-image cells were valid; image-conditioned cells needed a rerun, because of the input-forwarding bug in the last row of the table above. The original listed "use ai-toolkit directly" as an option if the gap persisted.
- **Better captions help less than fixing bugs.** Captions from a stronger multimodal model gave only a marginal improvement. The dtype bug was the real problem.

## Backlog

| ID | Item | Impact | Effort | Status |
|---|---|---|---|---|
| Q1 | Aspect-ratio bucketing (or multi-resolution) in precache and the dataset | High (quality) | M | Not built; single resolution per run |
| Q2 | Partial captions: fill missing captions with the trigger word, or fail loudly before training | Medium | S | Not built; uncaptioned images are skipped with a log warning |
| I1 | Sample images during Qwen-Image training | High (iteration) | M-H | Built |
| S1 | Precache once on rank 0 and share with the other ranks | Medium (speed) | M | Not built |
| I2 | Timeout on the multi-GPU dataset-ready wait | Low (reliability) | S | Built (no retry) |
| S3 | Configurable gradient accumulation | Medium | S | Not built (hardcoded to 1) |
| S2 | Re-enable `torch.compile` (try `max-autotune-no-cudagraphs`) | Medium (speed) | M | Not built; off in all templates |
| M1 | Generate the four 1/2/4/8-GPU WorkflowTemplates from one source (Argo validates GPU counts before parameter substitution) | Low | S-M | Not built |
| M2 | Document why MCP tools default to 4 GPUs and the HTTP API to 1 | Low | S | Not built |
| M3 | Track the upstream fix for bitsandbytes deprecation warnings (suppressed today) | Low | S | Open |

Other ideas not yet tried: higher weight decay (0.01), training against a quantized base, a Prodigy optimizer, and training with no trigger word at all.

## Consequences

The fixes took the in-house trainer from LoRAs that learned nothing or destroyed content to results rated acceptable, but not to the quality of the art team's ai-toolkit LoRA or the KREA reference.
The open backlog items are good first contributions: each is local to `containers/trainer/` or the WorkflowTemplates.
