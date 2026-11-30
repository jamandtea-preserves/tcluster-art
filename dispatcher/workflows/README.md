# Workflows

The dispatcher loads every ComfyUI API-format workflow in this directory (mounted from the
`comfyui-workflows` ConfigMap). Three examples ship here, all on Apache-2.0 weights. Together they
show how a folder of workflows becomes GPU pools.

Each workflow is up to three files:

| File | Purpose |
|---|---|
| `<name>.json` | The workflow graph in ComfyUI API format. Its loader nodes decide which pool it joins. |
| `<name>.meta.json` | Metadata: `resources.peak_vram_mib` (required for a pool), `pool_class`, and the OpenAI-compatible field mapping. |
| `<name>.warmup.json` | Optional asset-free inputs used to warm up a new pool pod. |

See [`docs/guides/dispatcher.md`](../../docs/guides/dispatcher.md) for the metadata schema and
pooling rules.

## The Examples

| Workflow | Model | Endpoint | Pool class | Peak VRAM (estimate) | Lands on |
|---|---|---|---|---|---|
| `t2i-qwen` | Qwen-Image-2512 fp8 + Lightning 4-step LoRA | `/v1/images/generations` | `critical` | 34,816 MiB | 40-48 GB GPUs |
| `edit-qwen` | Qwen-Image-Edit-2511 bf16 + Lightning 4-step LoRA | `/v1/images/edits` | `critical` | 57,344 MiB | 80 GB GPUs |
| `t2i-small` | FLUX.2 [klein] 4B | `/v1/images/generations` | `standard` | 18,688 MiB | 24 GB GPUs |

**The peak VRAM figures are estimates, not measurements.** Each is the sum of the published weight
file sizes (all kept resident, because pool pods run ComfyUI with `--highvram`) plus an allowance
for activations and the CUDA context. `peak_vram_notes` in each `.meta.json` shows the arithmetic.
Measure on your own cluster (for example with DCGM) and replace them; placement depends on them.

All three run in 4 steps at CFG 1. Every workflow uses only nodes built into ComfyUI, so they run
on the base image without custom nodes.

### Fingerprinting: `t2i-qwen`

The dispatcher reads each workflow's loader nodes and gives each model a role:

- **Primary** (`UNETLoader`, `CheckpointLoaderSimple`): the base model. Its filename is the pool
  key. `t2i-qwen` keys on `qwen_image_2512_fp8_e4m3fn.safetensors`.
- **Secondary** (`CLIPLoader`, `VAELoader`, ...): loaded alongside, but they don't split pools.
- **Transparent** (`LoraLoader`, `LoraLoaderModelOnly`): ignored for pooling. A LoRA is applied
  per prompt, so a workflow that adds a LoRA to the same base model joins the existing pool
  instead of needing a new GPU. `t2i-qwen` loads the Lightning LoRA this way.

`GET /pool-advisor` shows the result for all three policies. With these examples, `optimized` makes
three pools (one per base model), `per-workflow` also makes three, and `single` makes one pool that
must fit the largest workflow (57,344 MiB), so every replica would need an 80 GB GPU.

### The OpenAI Endpoints: `t2i-qwen`, `t2i-small` and `edit-qwen`

`.meta.json` maps OpenAI request fields onto node inputs. `t2i-qwen` and `t2i-small` are
`"type": "generation"`, so they serve `POST /v1/images/generations`:

```bash
curl -X POST "https://comfyui.example.com/v1/images/generations" \
  -H "Content-Type: application/json" \
  -d '{"model": "t2i-qwen", "prompt": "a lighthouse on a cliff at dusk", "size": "1328x1328",
       "extra_body": {"seed": 7, "steps": 4}}'
```

`prompt` and `size` map to the text-encode and latent nodes; `seed` and `steps` come through
`extra_body`. If no seed is sent, the dispatcher picks a random one. In `t2i-small`, width and
height feed both the latent and the FLUX.2 scheduler through two `PrimitiveInt` nodes, so `size`
maps onto those.

`edit-qwen` is `"type": "edit"`, so it serves `POST /v1/images/edits`. The upload replaces the
`LoadImage` node's input:

```bash
curl -X POST "https://comfyui.example.com/v1/images/edits" \
  -F model=edit-qwen \
  -F prompt="change the background to a clear blue sky, keep the shapes unchanged" \
  -F image=@dispatcher/workflows/example.png
```

The input is scaled to about one megapixel and the output keeps its aspect ratio, so the edit
workflow has no `size` mapping. To change the working size, override `megapixels` on node `7`
through the native or jobs API. The workflow's default input is `example.png`, which ComfyUI ships
in its `input/` folder and the image's entrypoint copies to the shared input volume. The
[`example.png`](example.png) here is a plain 512x512 test image (two flat shapes) for trying the
endpoint.

All three also work through the native API (`/workflows/<name>/prompt`) and the jobs API
(`/v1/jobs`, with an idempotency key), which take raw node overrides by node ID.

### A Second Pool on a Bigger GPU: `edit-qwen`

Each pool's pods may only run on nodes whose `nvidia.com/gpu.memory` label (set by NVIDIA GPU
Feature Discovery) is at least the pool's peak VRAM and less than twice it:

| Pool | Peak (MiB) | Allowed `gpu.memory` (MiB) | Fits |
|---|---|---|---|
| `t2i-small` | 18,688 | 18,688 to 37,375 | 24 GB cards |
| `t2i-qwen` | 34,816 | 34,816 to 69,631 | 40 GB and 48 GB cards |
| `edit-qwen` | 57,344 | 57,344 to 114,687 | 80 GB cards |

The upper bound keeps a small pool from taking a large GPU that a bigger pool needs. The bf16 edit
model is heavier than the fp8 text-to-image model, so `edit-qwen` gets its own pool on a bigger tier
without any configuration beyond its declared VRAM.

### Pool Classes: `t2i-small`

`pool_class` picks the scheduler queue and priority class for the pool, and the
`poolClassDefaults` entry in [`gitops/production/pool-config.yaml`](../../gitops/production/pool-config.yaml).
The two Qwen examples are `critical` (production traffic, 2 replicas there). `t2i-small` is
`standard`: 1 replica, the `standard` queue and priority class (which yield to `critical` under
KAI Scheduler), and a small GPU instead of a share of a large one.

### Warmup

When a new pod joins a pool, the dispatcher runs one workflow on it before routing traffic, so the
first real request doesn't pay for loading the models. `warmupOverrides` in `pool-config.yaml` names
the workflow for each pool's checkpoint. Each `.warmup.json` here overrides that workflow's inputs
for a small, single-step run that needs no uploaded files.

## Model Files

Pool pods load models from the shared models volume. Fetch these files with the platform's
downloader: the `download_model` MCP tool, `POST /api/models/downloads` on the platform service,
or the downloader image directly. Pass the Hugging Face path as the source and the ComfyUI
folder as the destination; the file lands under its own name. For example:

```bash
curl -X POST "http://platform.example.com/api/models/downloads" \
  -H "Content-Type: application/json" \
  -d '{"source": "Comfy-Org/Qwen-Image_ComfyUI/resolve/main/split_files/diffusion_models/qwen_image_2512_fp8_e4m3fn.safetensors",
       "dest_folder": "diffusion_models"}'
```

| File | Folder | Hugging Face source (repo / path) | Used by |
|---|---|---|---|
| `qwen_image_2512_fp8_e4m3fn.safetensors` | `diffusion_models` | `Comfy-Org/Qwen-Image_ComfyUI` / `split_files/diffusion_models/` | `t2i-qwen` |
| `Qwen-Image-2512-Lightning-4steps-V1.0-bf16.safetensors` | `loras` | `lightx2v/Qwen-Image-2512-Lightning` / repo root | `t2i-qwen` |
| `qwen_image_edit_2511_bf16.safetensors` | `diffusion_models` | `Comfy-Org/Qwen-Image-Edit_ComfyUI` / `split_files/diffusion_models/` | `edit-qwen` |
| `Qwen-Image-Edit-2511-Lightning-4steps-V1.0-bf16.safetensors` | `loras` | `lightx2v/Qwen-Image-Edit-2511-Lightning` / repo root | `edit-qwen` |
| `qwen_2.5_vl_7b_fp8_scaled.safetensors` | `text_encoders` | `Comfy-Org/Qwen-Image_ComfyUI` / `split_files/text_encoders/` | both Qwen examples |
| `qwen_image_vae.safetensors` | `vae` | `Comfy-Org/Qwen-Image_ComfyUI` / `split_files/vae/` | both Qwen examples |
| `flux-2-klein-4b.safetensors` | `diffusion_models` | `Comfy-Org/vae-text-encorder-for-flux-klein-4b` / `split_files/diffusion_models/` (also at the root of `black-forest-labs/FLUX.2-klein-4B`) | `t2i-small` |
| `qwen_3_4b.safetensors` | `text_encoders` | `Comfy-Org/vae-text-encorder-for-flux-klein-4b` / `split_files/text_encoders/` | `t2i-small` |
| `flux2-vae.safetensors` | `vae` | `Comfy-Org/vae-text-encorder-for-flux-klein-4b` / `split_files/vae/` | `t2i-small` |

About 89 GB in total. The `Comfy-Org` repositories repackage the upstream weights into the
single-file layout ComfyUI loads.

## Licenses

The workflow files here are part of this repository (Apache-2.0). The model weights are not; each
has its own license, which we checked on its model card in October 2026. Check again before you
rely on them.

| Model | Upstream | License |
|---|---|---|
| Qwen-Image-2512 | [Qwen/Qwen-Image-2512](https://huggingface.co/Qwen/Qwen-Image-2512) | Apache-2.0 |
| Qwen-Image-Edit-2511 | [Qwen/Qwen-Image-Edit-2511](https://huggingface.co/Qwen/Qwen-Image-Edit-2511) | Apache-2.0 |
| Qwen2.5-VL 7B (text encoder) | [Qwen/Qwen2.5-VL-7B-Instruct](https://huggingface.co/Qwen/Qwen2.5-VL-7B-Instruct) | Apache-2.0 |
| Qwen-Image-2512 Lightning LoRA | [lightx2v/Qwen-Image-2512-Lightning](https://huggingface.co/lightx2v/Qwen-Image-2512-Lightning) | Apache-2.0 |
| Qwen-Image-Edit-2511 Lightning LoRA | [lightx2v/Qwen-Image-Edit-2511-Lightning](https://huggingface.co/lightx2v/Qwen-Image-Edit-2511-Lightning) | Apache-2.0 |
| ComfyUI repackages of Qwen-Image and Qwen-Image-Edit | [Comfy-Org/Qwen-Image_ComfyUI](https://huggingface.co/Comfy-Org/Qwen-Image_ComfyUI), [Comfy-Org/Qwen-Image-Edit_ComfyUI](https://huggingface.co/Comfy-Org/Qwen-Image-Edit_ComfyUI) | Apache-2.0 |
| FLUX.2 [klein] 4B (with its VAE) | [black-forest-labs/FLUX.2-klein-4B](https://huggingface.co/black-forest-labs/FLUX.2-klein-4B) | Apache-2.0 |
| Qwen3 4B (text encoder) | [Qwen/Qwen3-4B](https://huggingface.co/Qwen/Qwen3-4B) | Apache-2.0 |
| ComfyUI repackage of FLUX.2 [klein] 4B | [Comfy-Org/vae-text-encorder-for-flux-klein-4b](https://huggingface.co/Comfy-Org/vae-text-encorder-for-flux-klein-4b) | Apache-2.0 |

Only the 4B FLUX.2 [klein] models are Apache-2.0. The 9B klein models and FLUX.2 [dev] are under
the FLUX Non-Commercial License, so don't swap them in for commercial use without a license from
Black Forest Labs.

## Adding or Changing a Workflow

After adding or changing workflows, regenerate the ConfigMap:

```sh
just sync-workflows    # or: python scripts/sync-workflows.py configmap
```

Then point `warmupOverrides` in `gitops/production/pool-config.yaml` at a workflow for each new
base model. The dispatcher hot-reloads both.
