# LoRA Training

This guide covers the end-to-end LoRA training feature of the platform: how to use it from the platform UI, MCP agents, or the HTTP API; how to pick the right preset and GPU count; how to monitor a run; and, for developers, how the trainer is built and where to make changes.

For the MLflow side of training (runs, metrics, model registry, troubleshooting), see **[mlflow.md](mlflow.md)**. This guide links to it in the right places but doesn't duplicate it.

## Contents

- [What LoRA training is](#what-lora-training-is)
- [Model licenses](#model-licenses)
- [Quick start: three ways to launch a run](#quick-start-three-ways-to-launch-a-run)
- [The training lifecycle](#the-training-lifecycle)
- [Working with datasets](#working-with-datasets)
- [Captioning: three paths](#captioning-three-paths)
- [Submitting a training job](#submitting-a-training-job)
- [Training presets: which to pick](#training-presets-which-to-pick)
- [Choosing num_gpus: 1, 2, 4, or 8](#choosing-num_gpus-1-2-4-or-8)
- [Monitoring a training job](#monitoring-a-training-job)
- [Using the trained LoRA](#using-the-trained-lora)
- [Troubleshooting](#troubleshooting)
- [Developer guide](#developer-guide)
- [API reference](#api-reference)
- [Related docs](#related-docs)

---

## What LoRA training is

LoRA (Low-Rank Adaptation) is a parameter-efficient fine-tuning technique for large diffusion models. Instead of retraining the whole base model (20B parameters for Qwen-Image, 12B for Flux), you train a small set of low-rank "adapter" matrices that modify the base model's attention and feed-forward layers. The adapters are tens of MB, tiny compared to the base model, and load on top of any compatible base checkpoint at inference time.

Typical use on this platform: train a LoRA on ~20–100 reference images of a style, character, or object. Ship the resulting `.safetensors` file, reference it from a ComfyUI workflow via `LoraLoader`, and the base model now produces that style/character/object when the trigger word appears in the prompt.

The platform automates the full flow: dataset upload → auto-caption → training → model registration → LoRA available in ComfyUI. No manual scripts or GPU logins required.

**Base models supported today:**

| Model | HF name | Training VRAM | Notes |
|---|---|---|---|
| Qwen-Image | `Qwen/Qwen-Image` | ~17 GB | 20B flow-matching transformer; NF4 quantization enabled by default |
| Qwen-Image-2512 | `Qwen/Qwen-Image-2512` | ~17 GB | Same architecture, later checkpoint |
| FLUX.1-dev | `black-forest-labs/FLUX.1-dev` | ~24 GB | 12B flow-matching transformer; bf16, no quantization |

Both families use `diffusers`, `accelerate` and `peft` as libraries, driven by the trainer's own loop (see the [Developer guide](#developer-guide)).

## Model licenses

The platform downloads weights at run time; none ship in this repository. You are responsible for the license of each model you use:

- **Qwen-Image** and **Qwen-Image-2512** are Apache-2.0. They are the recommended base for the worked examples.
- **FLUX.1-dev** is under the FLUX.1 [dev] Non-Commercial License and is gated on Hugging Face. Accept Black Forest Labs' terms before using it, and get a commercial license from them for commercial use.
- **JoyCaption** (`fancyfeast/llama-joycaption-beta-one-hf-llava`), used for auto-captioning, declares no license on its model card. It is built on Llama 3.1, so treat its weights as carrying the Llama 3.1 Community License terms. If that does not suit you, bring your own captions ([Path 2](#path-2-bring-your-own-captions)) or use bare trigger words ([Path 3](#path-3-bare-trigger-word-uncaptioned-datasets)).

---

## Quick start: three ways to launch a run

### Platform UI

1. Open the platform UI (on your private network; see [getting-started.md](getting-started.md)).
2. Click the **Datasets** tab, then **New Dataset**.
3. Enter a name, pick a type (`character` / `style` / `object`), and set a trigger word. Submit.
4. Drag-and-drop your reference images into the upload zone on the dataset detail page.
5. Click **Auto Caption** (this is a separate workflow that runs in the background).
6. Once captions finish, switch to the **LoRA Training** tab.
7. Fill in the training form: select the dataset, base model, LoRA name, preset, and number of GPUs.
8. Click **Start Training**. A job card appears in the **Jobs** section; click it to see status, step list, and the MLflow link.

### MCP agent

```
create_dataset(name="mystyle", type="style", trigger_word="mystyle")
get_upload_urls(dataset_id="…", filenames=["img1.jpg","img2.jpg", …])
# (agent uploads images to the presigned URLs)
auto_caption(dataset_id="…")
start_training(
    dataset_id="…",
    base_model="Qwen/Qwen-Image",
    preset="qwen-style",
    lora_name="mystyle-v1",
)
training_status(workflow_name="lora-training-…")   # poll until Succeeded
list_loras()                                        # confirm it's registered
```

`start_training` defaults to `num_gpus=4` when called via MCP (see [Choosing num_gpus](#choosing-num_gpus-1-2-4-or-8) for why).

### HTTP API

```bash
BASE=http://platform.example.com

# Create dataset
curl -X POST "$BASE/api/datasets" -H 'content-type: application/json' \
  -d '{"name":"mystyle","type":"style","trigger_word":"mystyle"}'

# Get upload URLs
curl -X POST "$BASE/api/datasets/$ID/upload-urls" -H 'content-type: application/json' \
  -d '{"filenames":["img1.jpg","img2.jpg"]}'

# PUT images to presigned URLs (omitted)

# Trigger captions
curl -X POST "$BASE/api/datasets/$ID/caption"

# Start training
curl -X POST "$BASE/api/training/jobs" -H 'content-type: application/json' \
  -d '{
    "dataset_id":"'$ID'",
    "base_model":"Qwen/Qwen-Image",
    "preset":"qwen-style",
    "lora_name":"mystyle-v1",
    "num_gpus":4
  }'
```

The HTTP API defaults to `num_gpus=1` when unset (back-compat for older callers); always pass it explicitly.

Full endpoint list in [API reference](#api-reference) below.

---

## The training lifecycle

Every training job goes through the same three Argo workflow steps:

```
dataset-id ──► caption (optional) ──► train-lora ──► register ──► LoRA in /models/loras/
```

1. **caption**: runs `caption.py` (JoyCaption) on 1 GPU. Reads images from S3, writes `.txt` caption sidecars back to S3. Skipped if you set `skip_caption=true` in your submission. Not logged to MLflow.

2. **train-lora**: runs `run_training.py` inside the trainer image. This is the main step:
   - Rank 0 downloads the dataset from S3 to `/tmp/dataset/`
   - Starts an MLflow run, logs params/tags/dataset input
   - Resolves the model adapter for the base model (`QwenImageAdapter` / `FluxAdapter`)
   - Loads the base model, injects LoRA adapters, builds the optimizer
   - Precaches latents and text embeddings (frees VAE + text encoder)
   - Training loop: forward → flow-matching loss → backward → optimizer step → log metrics
   - Uploads checkpoints to S3 every N steps (async thread, rank 0 only)
   - On completion: saves the LoRA `.safetensors`, uploads the final artifact + sample images to S3 and MLflow

3. **register**: runs `register.py` on a lightweight pod:
   - Downloads the final `.safetensors` from S3 to the shared model volume (`/models/loras/{lora_name}.safetensors`)
   - Computes SHA256 (`lora_hash`) for content-addressed identity
   - Writes a `registry/{uuid}.json` metadata record to S3
   - Registers the LoRA in the MLflow model registry via `create_external_model` + `register_model` (this is what `list_loras` and the UI read)

The whole DAG is defined in `gitops/platform/training/workflow-template.yaml` (and the 2/4/8-GPU variants). Details in the [WorkflowTemplates](#workflowtemplates) section below.

---

## Working with datasets

### S3 layout

Everything lives in the datasets bucket (`your-bucket-datasets` in the examples; configured per deployment, see [deploying.md](../deploying.md)):

```
s3://your-bucket-datasets/
├── datasets/
│   └── {dataset-id}/
│       ├── metadata.json           ← platform-service record (id, name, type, trigger_word, status)
│       ├── images/
│       │   ├── image1.jpg
│       │   └── image2.png
│       └── captions/
│           ├── image1.txt          ← written by caption.py or you
│           └── image2.txt
├── outputs/
│   └── {lora-name}/
│       ├── final/
│       │   └── *.safetensors
│       ├── samples/
│       │   └── sample_*.png
│       └── checkpoints/
│           ├── checkpoint-500/
│           └── checkpoint-1000/
└── registry/
    └── {uuid}.json                 ← one per registered LoRA
```

### Creating a dataset

**UI**: Datasets tab → "New Dataset" → fill the form.

**MCP/HTTP**: `create_dataset` / `POST /api/datasets`. Takes `name`, `type`, `trigger_word`. Returns a `{id, status: "created"}` response. You'll use the `id` for all subsequent calls.

The `type` field (`character` / `style` / `object`) selects the default JoyCaption prompt template when auto-captioning, but doesn't gate anything in the trainer itself.

### Uploading images

You upload directly to S3 using presigned PUT URLs. The UI's drag-and-drop does this automatically; for MCP/HTTP you call `get_upload_urls` / `POST /api/datasets/{id}/upload-urls` with a list of filenames, get back a URL per file (valid for 15 min), and PUT the file contents to each.

Supported image types: `.png`, `.jpg`, `.jpeg`, `.webp`. Maximum 500 images per dataset.

Typical dataset sizes:
- **Character LoRAs**: 15–30 images
- **Style LoRAs**: 30–100 images for good coverage
- **Object LoRAs**: 10–20 images if angles vary
- **Minimum**: ~10 images (below this, the LoRA overfits to single-image details)

---

## Captioning: three paths

Training datasets need captions. The trainer uses them as the text prompt during each step so the model learns to associate your images with the words in the caption (especially your trigger word). There are three ways to get captions in place.

### Path 1: auto-caption (the default)

**What it does**: runs JoyCaption on 1 GPU, generates a 1–2 sentence caption per image describing the content, and prepends your `trigger_word` to each caption before writing it to S3.

**When it runs**:
- As a separate workflow when you call `auto_caption` / `POST /api/datasets/{id}/caption` / click **Auto Caption** in the UI
- Inline as the first step of a training workflow if you submit with `skip_caption=false` (the default)

**How to trigger explicitly** (recommended: gives you a chance to review captions before training):
```
auto_caption(dataset_id="…")
```
Then open the dataset detail page in the UI and review/edit each caption before training.

**Output**: `.txt` sidecars written to `s3://.../datasets/{id}/captions/{stem}.txt`. Each file contains `{trigger_word}, {generated caption}`.

### Path 2: bring-your-own captions

If you already have per-image captions (from your own pipeline, a previous training run, or another captioning model), upload them as `.txt` sidecars next to each image. The trainer uses them verbatim.

**Caveat**: the bring-your-own path **does not auto-prepend the trigger word**. If you want your trigger word in the prompt, include it in each `.txt` file yourself. Only the auto-caption path prepends it automatically.

**How to submit with pre-existing captions**: pass `skip_caption=true` in your training submission so the workflow doesn't re-run JoyCaption.

### Path 3: bare trigger word (uncaptioned datasets)

If you have no `.txt` sidecars at all and submit with `skip_caption=true`, the trainer falls back to writing your bare trigger word as the prompt for every image. This is the standard pattern for training a "style" LoRA where per-image content descriptions don't matter: you just want the model to associate the style with the trigger word.

The fallback only triggers when **zero** images in the dataset have sidecars. A partial-caption dataset (some labeled, some not) is treated as a user error: the labeled ones are kept, unlabeled ones skipped, and if that produces zero rows the run fails fast with a clear error.

See `containers/trainer/dataset_io.py` for the exact logic.

### Caption review UI

On a dataset's detail page in the UI, each image is rendered with its caption below. Click a caption to edit inline; the change saves to S3 via `PUT /api/datasets/{id}/images/{name}/caption`. Edit captions before starting training: once training starts, the captions are baked into the training pod's local copy and subsequent dataset edits won't affect the in-flight run.

---

## Submitting a training job

### Fields

| Field | Required | Default | Notes |
|---|---|---|---|
| `dataset_id` | yes | | The dataset to train on |
| `base_model` | yes | | `Qwen/Qwen-Image`, `Qwen/Qwen-Image-2512`, `black-forest-labs/FLUX.1-dev` |
| `preset` | yes | | See [preset table](#training-presets-which-to-pick) |
| `lora_name` | yes | | Output file name (no extension) |
| `trigger_word` | | dataset's | Override the dataset's default trigger word for this run |
| `skip_caption` | | `false` | `true` if captions are already in place |
| `num_gpus` | | MCP=4, HTTP=1 | 1, 2, 4 or 8. See [Choosing num_gpus](#choosing-num_gpus-1-2-4-or-8) |
| `training_type` | | dataset's type | `character`, `style` or `object`; selects caption mode and registry metadata |
| `mlflow_experiment` | | `lora/{lora_name}` | Group runs into one MLflow experiment |
| `steps` | (custom only) | preset-defined | Custom preset only |
| `learning_rate` | (custom only) | preset-defined | Custom preset only |
| `lora_rank` | (custom only) | preset-defined | Custom preset only |
| `resolution` | (custom only) | `1024` | Custom preset only |

### What happens after you submit

1. `platform-service` picks the `WorkflowTemplate` variant for `num_gpus` (1 → `lora-training`, 2 → `lora-training-2gpu`, etc.); see `training.go::templateRefForGPUs`
2. `platform-service` calls Argo's submit-from-template endpoint with your parameters
3. Argo returns a workflow name like `lora-training-1776174105` (1 GPU) or `lora-training-4gpu-1776174105` (multi-GPU variants)
4. The workflow enters `Pending` (waiting for GPU), then `Running`, then `Succeeded` / `Failed`
5. The first step (auto-caption) runs on 1 GPU and takes ~1 min for a 40-image dataset
6. The second step (train-lora) runs on `num_gpus` GPUs and takes the bulk of the time
7. The third step (register) is lightweight (~30s)

You can follow along in the UI **Jobs** list, via `training_status(workflow_name=…)` from an MCP agent, or with `kubectl get workflow -n comfyui <name>`.

### Starting a job from an existing caption set

If you already auto-captioned a dataset and just want to train again with different parameters:

```
start_training(
    dataset_id="…",
    base_model="Qwen/Qwen-Image",
    preset="qwen-character",
    lora_name="my-char-v2",
    skip_caption=true,          # don't re-run JoyCaption
)
```

Auto-caption is idempotent (it overwrites the same `.txt` sidecars), so re-running it is safe, just wasteful of GPU time.

---

## Training presets: which to pick

Presets are defined in `platform-service/internal/service/training.go::presetConfig` and listed by `GET /api/training/presets`. Picking a preset sets `steps`, `learning_rate`, and `lora_rank`; resolution is always 1024 unless overridden via `custom`.

| Preset | Steps | LR | Rank | Training type | Use when |
|---|---:|---:|---:|---|---|
| `character-quick` | 1000 | 1e-4 | 16 | character | First draft of a character LoRA, iterating on captions |
| `character-quality` | 2500 | 5e-5 | 32 | character | Final character LoRA, quality matters more than speed |
| `style` | 2000 | 1e-4 | 16 | style | Flux style LoRA |
| `object` | 1500 | 1e-4 | 16 | object | Flux object LoRA (props, vehicles, etc.) |
| `qwen-style` | 2500 | 1e-4 | 16 | style | Qwen-Image style LoRA (more steps for Qwen's slower convergence) |
| `qwen-character` | 2000 | 5e-5 | 32 | character | Qwen-Image character LoRA |
| `custom` | you | you | you | dataset's | Passes `steps`/`learning_rate`/`lora_rank`/`resolution` through |

### Preset vs base model

The preset name doesn't force a base model: you could pair `character-quality` with `Qwen/Qwen-Image` if you wanted Qwen-character training with a lower LR. But the `qwen-*` presets exist because Qwen-Image needs slightly different hyperparameters (more steps, different rank). If you're on Qwen, start with `qwen-*`.

### LoRA rank

`lora_rank` is the inner dimension of the LoRA matrices. Higher rank = more capacity = more expressive, but also more parameters to train and a larger output file.

- Rank 16 (default for quick/style/object): ~85 MB safetensors for Flux, trains fast
- Rank 32 (default for quality/character): ~170 MB, more capacity for structural detail
- Rank 64: ~340 MB, noticeably more style capacity; in our experiments it gave the strongest illustrated-style results on Flux when paired with LR 3e-4 and 500+ steps

`lora_alpha` is set equal to `lora_rank` (scaling = 1.0) to match the diffusers reference implementation, so LoRA weights load correctly in ComfyUI at `strength=1.0` without alpha compensation.

### Training dynamics

The training loop uses several techniques to improve LoRA quality:

- **Cosine LR with 10% warmup**: prevents early overshooting and lets the model settle at the end.
- **Logit-normal (sigmoid) timestep sampling**: concentrates training on intermediate noise levels where style features are learned.
- **Per-epoch cache shuffling**: shuffles the precached latent/embedding indices each epoch for gradient diversity. The first epoch is sequential for a deterministic baseline.
- **Latent dtype casting**: latents are cast to bf16 (the weight dtype) after normalization to match the transformer's precision. This matters: float32 latents with a bf16 transformer degrade style learning.

### Optimizer

Flux uses standard `torch.optim.AdamW`. The 8-bit variant (`bitsandbytes.AdamW8bit`) is used only for Qwen-Image, where the NF4-quantized 20B transformer makes VRAM tight. AdamW8bit has broken CUDA kernels on SM90 (H100/Hopper) GPUs in bitsandbytes <= 0.49.2.

### Checkpoint management

Checkpoints are saved every 500 steps and uploaded to S3 asynchronously. To prevent disk exhaustion on long runs, the uploader prunes old local checkpoints after upload, keeping only the 2 most recent on disk. S3 retains all checkpoints for resume after preemption. Training pods request 50Gi ephemeral storage.

---

## Choosing num_gpus: 1, 2, 4, or 8

This is the most consequential knob you'll touch. The short answer: **pick 4 by default** (MCP already does), if your nodes have 4 GPUs. Longer answer below.

### How multi-GPU training works here

When `num_gpus > 1`, `run_training.py` detects this in `distributed.py::maybe_self_exec()` and re-execs itself under `accelerate launch --num_processes={N}`. Each rank loads the model onto one GPU, `accelerator.prepare(dataloader)` wraps the DataLoader in a `DistributedSampler` so each rank sees a disjoint shard of the dataset, and gradients are all-reduced across ranks after each step.

**Bounds**: valid values are 1, 2, 4, 8. Anything else is rejected at submit time. The bounds exist because (a) each value has a matching `WorkflowTemplate` variant and (b) Argo can't parameterize resource requests via `{{workflow.parameters.X}}`, so there are four near-identical YAML files and the service routes to them at submit time.

### What each choice buys you

Measured on a 45-image style dataset (Qwen-Image-2512, rank 16, resolution 1024, `TORCH_COMPILE=0`, eager mode) on A100-40GB GPUs connected by NVLink:

| num_gpus | s/step | samples/step | samples/sec | 1000-step wall clock |
|---:|---:|---:|---:|---:|
| 1 | 2.34 | 1 | 0.43 | ~41 min |
| 4 | 2.33 | 4 | 1.72 | ~41 min |
| 8* | ~2.3 | 8 | 3.44 | ~41 min |

*8-GPU projected from the 1→4 scaling; not measured.

In the team walkthrough of April 2026 (before the library trainer), a training run took "anywhere
from 20 minutes to about an hour".

**The per-step wall clock is essentially constant** because each rank still does local batch=1 on the same-size transformer, and the gradient all-reduce over NVLink is cheap. What changes is the **effective batch size**: one optimizer step now processes 4 samples' worth of gradient instead of 1.

Two ways to spend that 4× bigger effective batch:

**Option A: same step count, better quality.** Leave `steps=1000`; the effective batch size becomes 4. Each optimizer step sees 4× more data, so gradient quality per step is higher, which tends to produce a better final LoRA at the same step budget. Wall clock stays the same (~41 min).

**Option B: scale down steps, faster wall clock.** Cut `steps` to ~250 (one quarter). Wall clock drops to ~10 min. This only works if the loss curve converges by step ~250, which for a LoRA on ~45 images it usually does, especially for style.

**Rule of thumb**: option A is the safer default. If you're iterating quickly on captions and want fast feedback, option B with `character-quick` at 250 steps works fine for a first draft.

### LR tuning for multi-GPU

With a larger effective batch, a common rule of thumb for Adam-like optimizers is to scale the learning rate by `sqrt(world_size)`:

| num_gpus | LR scale | `qwen-style` LR |
|---:|---:|---:|
| 1 | 1.0× | 1e-4 |
| 2 | 1.41× | 1.4e-4 |
| 4 | 2.0× | 2e-4 |
| 8 | 2.83× | 2.8e-4 |

**In practice**: the platform doesn't auto-scale LR. If you're running 4-GPU and see the loss curve plateauing higher than your 1-GPU baseline, raise LR via the `custom` preset. If the loss curve looks the same as 1-GPU, leave it alone.

### Decision guide

| Situation | Pick |
|---|---|
| Default / "just train it" | **4 GPUs** |
| Dataset <10 images | **1 GPU** (DDP overhead dominates, samples-per-step fragmentation hurts) |
| Cluster is busy and you want a run to start now | **1 or 2 GPUs** (the scheduler can pack these onto partly used nodes) |
| Benchmarking throughput across GPU counts | **8 GPUs** |
| Running 5+ experiments in parallel and you don't care about individual speed | **1 GPU each** |
| First time using a new preset | **1 GPU** (baseline convergence shape, easier to debug) |
| Production retrain of a known-good LoRA | **4 GPUs** |

### Resource requests per template variant

Each WorkflowTemplate variant scales CPU and memory with GPU count (`training.go::resourcesForGPUs`):

| num_gpus | CPU | Memory | GPU |
|---:|---:|---:|---:|
| 1 | 4 | 32 Gi | 1 |
| 2 | 8 | 64 Gi | 2 |
| 4 | 16 | 128 Gi | 4 |
| 8 | 32 | 240 Gi | 8 |

The 8-GPU memory is capped at 240 Gi (not the proportional 256) to leave kubelet and system headroom on a full 8-GPU node. Adjust these to your node shapes.

---

## Monitoring a training job

### The platform UI (at-a-glance status)

Click the **LoRA Training** tab, find your job in the **Jobs** list, click it. The inline detail panel shows:
- Workflow name, status (Pending/Running/Succeeded/Failed)
- Step list (caption / train-lora / register) with per-step phase
- **MLflow: View live metrics →** link that opens the MLflow run page in a new tab
- Sample images (once training completes and register runs)

### MLflow (metric curves)

The MLflow run shows loss/lr curves, GPU/CPU/RAM system metrics, the dataset breadcrumb, and the final artifact. See **[mlflow.md](mlflow.md)** for the full guide: which tabs to click, which metric keys mean what, the browser staleness gotcha, and troubleshooting.

The fastest path: click the MLflow link from the UI job card, or open your MLflow UI (e.g. `http://mlflow.your-tailnet.ts.net/`) and pick the experiment.

### MCP tools (agent-driven polling)

```
training_status(workflow_name="lora-training-…")      # one-shot status check
training_metrics(workflow_name="lora-training-…")     # loss/lr summary + latest GPU metrics
training_logs(workflow_name="lora-training-…", tail_lines=200)   # tail of train-lora pod stdout
list_training_jobs()                                   # all jobs across recent history
```

`training_metrics` is the most agent-friendly: it returns EMA, rolling-50 average and first-half-vs-last-half means instead of the full step series, which fits in an LLM context cleanly.

### kubectl (everything else)

```bash
# Workflow status
kubectl get workflow -n comfyui lora-training-<id>

# All pods for the workflow
kubectl get pods -n comfyui -l workflows.argoproj.io/workflow=lora-training-<id>

# Tail the train-lora pod's main container
kubectl logs -n comfyui <pod-name> -c main -f --tail=100

# GPU utilization live
kubectl exec -n comfyui <pod-name> -c main -- nvidia-smi
```

Workflow pods are removed after Argo's retention period. MLflow is the long-term record; `kubectl logs` is only useful while the workflow still exists.

---

## Using the trained LoRA

After the **register** step succeeds:

1. **Shared model volume**: `/models/loras/{lora_name}.safetensors` is available to all ComfyUI instances and pool pods immediately (no pod restart: ComfyUI's LoraLoader reads the directory on each workflow run).
2. **S3 registry record**: `s3://your-bucket-datasets/registry/{uuid}.json` contains metadata (trigger_word, base_model, training_type, sample_images, training_params, lora_hash).
3. **MLflow model registry**: `{lora_name}` registered model with auto-incrementing versions. Training the same `lora_name` twice produces v1, v2, v3 linked to their source runs. See [mlflow.md](mlflow.md#model-registry) for the detail.
4. **UI**: the LoRA appears in the **Trained LoRAs** list of the **LoRA Training** tab. Click it for sample images and metadata.

To bring in a LoRA trained elsewhere, upload it with `POST /api/loras/upload`. To copy an intermediate checkpoint from S3 onto the shared volume, use `POST /api/loras/promote`.

### Referencing it in a ComfyUI workflow

In ComfyUI, add a `LoraLoader` (or `LoraLoaderModelOnly`) node, set `lora_name` to `{lora_name}.safetensors`, plug it into your base-model → sampler chain, and include the trigger word in your positive prompt:

```
mystyle, a cinematic landscape at dusk with volumetric light
```

The LoRA's strength is controlled by the node's `strength_model` (and `strength_clip`) parameters. Start at `1.0` and lower it if the style overwhelms the prompt.

Deployed through the dispatcher, a workflow that only adds a LoRA to an existing base model joins that base model's existing pool: LoRA loaders don't change the workflow's fingerprint, so no new GPU pod is needed.

### Multiple versions of the same LoRA

Training with the same `lora_name` twice overwrites `/models/loras/{lora_name}.safetensors`. The MLflow registry keeps both versions; the S3 registry writes a new `{uuid}.json` each time. The UI shows the latest version.

If you want to keep older versions accessible, name them explicitly: `mystyle-v1`, `mystyle-v2`.

---

## Troubleshooting

### Training failed immediately with "dataset has no images"

The dataset upload didn't complete, or the upload went to the wrong S3 prefix. Check:
```bash
aws s3 ls --recursive s3://your-bucket-datasets/datasets/<id>/images/
```

If empty, re-upload. If populated, check that filenames match what's in `metadata.json`.

### Training failed with `DatasetEmptyError`

You submitted with `skip_caption=true` on a dataset where some but not all images have captions, and the captioned subset is empty after filtering. Re-upload the missing `.txt` sidecars, re-run auto-caption to regenerate them all, or delete all sidecars and rely on the [bare trigger-word fallback](#path-3-bare-trigger-word-uncaptioned-datasets).

### Training hit CUDA OOM at step 2

A known failure mode for Qwen-Image NF4 + AdamW8bit + `torch.compile` on A100-40GB. The first step fits; step 2 allocates optimizer state and pushes peak VRAM over 40 GiB.

**Fix**: the `TORCH_COMPILE=0` env var disables compile and keeps VRAM at ~17 GiB. It is set in all four WorkflowTemplate variants. If you see OOM on a recent run, grep the pod logs for `TORCH_COMPILE` to confirm the env var is set.

To re-enable compile (for performance experiments), patch the WorkflowTemplates. See the compile block in `trainer/loop.py`. The known-incompatible mode is `reduce-overhead` (CUDA graphs reject BitsAndBytes' in-place mutation); `default` mode compiles but OOMs on 40 GB GPUs; `max-autotune-no-cudagraphs` is untested.

### Training ran but loss never dropped / sample images are pure noise

Usually a learning rate / rank mismatch. Try:
1. Drop LR by 10× (1e-4 → 1e-5) via a custom preset
2. Increase rank (16 → 32)
3. Check that captions actually contain the trigger word (grep the `.txt` files in the dataset)
4. Check that the run used the dataset you intended, in the MLflow run's Datasets tab (the `dataset_s3_uri` param)

### MLflow run has no loss curve, only system metrics

Almost always the [browser staleness gotcha](mlflow.md#browser-staleness-gotcha): hard-refresh. If that doesn't help, grep the trainer pod log for MLflow warnings or tracebacks. Also see [mlflow.md troubleshooting](mlflow.md#troubleshooting).

### Multi-GPU run stuck at step 1 with ranks waiting

One rank is blocked, usually in a collective op (`all_reduce`, `barrier`). Common causes:
- One rank crashed in a different code path; check all rank logs, not just rank 0
- NCCL timeout on a rank that's doing significantly more work (e.g. rank 0 doing an upload while others wait)

Check per-rank stdout:
```bash
kubectl logs -n comfyui <pod> -c main | grep "rank="
```

All ranks should log the same step numbers. If rank 3 is at step 50 and rank 0 is at step 100, rank 3 hit a slow path (precache? checkpoint?).

### Workflow stuck in `Pending` for >5 min

No GPU capacity. Check node availability:
```bash
kubectl get nodes -l nvidia.com/gpu.present=true
kubectl describe node <gpu-node> | grep -A 4 "Allocated resources"
```

If all GPUs on your multi-GPU nodes are allocated and you submitted a 4-GPU job, wait for a running job to finish, submit a 1-GPU variant, or scale down a ComfyUI serving pool temporarily.

Also check scheduler events:
```bash
kubectl get events -n comfyui --sort-by=.lastTimestamp | tail -20
```

### Captions look garbled or have the wrong trigger word

Auto-caption uses a JoyCaption prompt template keyed off `training_type`. The training type is resolved in this order: explicit `training_type` parameter > dataset metadata type (from S3) > preset default. So a `custom` preset on a style dataset automatically gets style-mode captioning. If you created the dataset with the wrong type, edit captions manually in the UI before training.

### MLflow experiment grouping

By default, each LoRA gets its own MLflow experiment (`lora/{lora_name}`). During hyperparameter sweeps, set `mlflow_experiment` to group all variant runs into one experiment for side-by-side comparison:

```
start_training(..., mlflow_experiment="lora/mystyle-exploration")
```

This enables MLflow's parallel coordinates, loss-curve overlay, and metric sorting across runs.

---

## Developer guide

This section is for people changing the trainer itself: adding a model family, tweaking the training loop, debugging a new failure mode.

### Repository layout

```
containers/trainer/
├── Containerfile                  # multi-stage build: CUDA base → torch → trainer deps → app
├── requirements.txt               # pinned ML stack (diffusers, accelerate, peft, bitsandbytes, ...)
├── run_training.py                # thin CLI entrypoint
├── caption.py                     # JoyCaption auto-captioning CLI (separate entrypoint)
├── register.py                    # post-training sync to the model volume + S3 record + MLflow registry
├── config.py                      # TrainingConfig dataclass (CLI args + env)
├── orchestrator.py                # job flow: self-exec → download → train → upload → finalize
├── dataset_io.py                  # S3 download, caption sidecars, unlabeled fallback
├── checkpoints.py                 # resume + async S3 upload thread
├── distributed.py                 # rank detection, accelerate self-exec, dataset-ready sentinel
├── mlflow_run.py                  # MLflow run lifecycle context manager
├── errors.py                      # typed exception hierarchy
└── trainer/                       # the training library
    ├── loop.py                    #   shared training loop for all model families
    ├── dataset.py                 #   image-folder LoRA dataset (direct PIL)
    ├── losses.py                  #   flow-matching timestep sampling + weighted loss
    ├── precache.py                #   latents + text-embedding precache
    ├── checkpoint.py              #   save/resume helpers
    └── adapters/
        ├── __init__.py            #   imports self-register every adapter
        ├── base.py                #   ModelAdapter ABC, AdapterInputs, resolve_adapter()
        ├── qwen_image.py          #   QwenImageAdapter (NF4 quantization)
        └── flux.py                #   FluxAdapter (bf16)
```

The code path is: `run_training.py` → `orchestrator.main()` → `trainer.loop.train(inputs, adapter)`, where the adapter comes from `resolve_adapter(base_model)`.

`diffusers`, `accelerate` and `peft` are used as libraries: the loop builds the `Accelerator`, injects LoRA with `peft`, and calls the adapter for everything model-specific. The flow-matching math, the LoRA target modules and the checkpoint/resume conventions follow the diffusers DreamBooth LoRA example scripts (Apache-2.0); see the NOTICE file.

The orchestrator never imports torch, diffusers or peft. They are loaded lazily inside `train()`, so `distributed.maybe_self_exec()` can re-exec under `accelerate launch` before any CUDA state exists.

### The ModelAdapter interface

Each model family implements `ModelAdapter` (`trainer/adapters/base.py`). Required methods:

| Method | Purpose |
|---|---|
| `matches(base_model)` (classmethod) | Does this adapter handle that HF model name? |
| `variant(base_model)` | A short variant label for logging and MLflow tags |
| `load_models(inputs, accelerator)` | Load transformer, VAE, text encoder(s), tokenizer(s), scheduler |
| `encode_prompt(...)` | Text → embeddings used by the precache |
| `forward_step(...)` | One transformer forward pass on noisy latents |
| `compute_target(...)` | The flow-matching target for the loss |
| `save_lora(...)` | Write the trained LoRA weights in a ComfyUI-loadable `.safetensors` |

Optional hooks with defaults: `prepare_pixels`, `normalize_latents`, `cleanup_after_precache` (free the VAE and text encoder after precaching) and `generate_samples` (sample images at the end of training).

`resolve_model_path(base_model)` returns a pre-downloaded copy under `/models/checkpoints/` (on the shared model volume) when one exists, and otherwise the HF hub name, so adapters don't re-download multi-GB base models on every run.

### Adding a new model family

1. **Write `trainer/adapters/<family>.py`** with a `ModelAdapter` subclass decorated `@register_adapter`.
2. **Register it** by adding `from . import <family> as _<family>` to `trainer/adapters/__init__.py`. Order matters: more specific adapters first.
3. **Verify** with `resolve_adapter("<base_model_name>")`, then add presets in `platform-service/internal/service/training.go` if the family needs different hyperparameters.

No changes are needed to `loop.py`, `orchestrator.py`, `run_training.py`, or the rest of `platform-service/`. Rebuild the trainer image and submit a test run.

### CLI contract

The WorkflowTemplates invoke the trainer with a fixed CLI:

```
python3 run_training.py \
    --dataset-s3-uri s3://your-bucket-datasets/datasets/{id} \
    --base-model "Qwen/Qwen-Image" \
    --trigger-word "mystyle" \
    --output-name "mystyle-v1" \
    --steps 2500 --lr 1e-4 --rank 16 --resolution 1024
```

Changing it requires updating the four `gitops/platform/training/workflow-template*.yaml` variants and the submit builder in `platform-service/internal/service/training.go`.

### Environment variables

Set on the `train-lora` container via `gitops/platform/training/workflow-template*.yaml`:

| Env var | Template value | Purpose |
|---|---|---|
| `NUM_GPUS` | `"1"` / `"2"` / `"4"` / `"8"` | Drives the `accelerate launch` self-exec in `distributed.py::maybe_self_exec` |
| `TORCH_COMPILE` | `"0"` | Kill switch for `torch.compile` (the code default is on). See the OOM note above |
| `TORCH_COMPILE_MODE` | unset (`default`) | Compile mode override. Never `reduce-overhead` with BitsAndBytes quantization |
| `MLFLOW_TRACKING_URI` | in-cluster MLflow URL | MLflow server; tracking is skipped if unset |
| `MLFLOW_EXPERIMENT_NAME` | from the `mlflow-experiment` parameter | Experiment name (code default `lora-training`) |
| `MLFLOW_UI_URL` | browser-facing MLflow URL | Used to build the `mlflow_run_url.txt` output parameter |
| `ARGO_WORKFLOW_NAME` | `{{workflow.name}}` | Tagged on the MLflow run for cross-linking |
| `ARGO_WORKFLOW_NAMESPACE` | `{{workflow.namespace}}` | Same |
| `HF_TOKEN` | from secret `hf-secrets` | For pulling gated base models from the HF Hub |

The `register-lora` container also gets `MLFLOW_TRACKING_URI`, and receives `mlflow-run-id` as an Argo output parameter from the `train-lora` step. Your deployment's values for the MLflow URLs and the datasets bucket go in the overlay; see [deploying.md](../deploying.md).

### WorkflowTemplates

Four near-identical YAML files in `gitops/platform/training/`:
- `workflow-template.yaml` (1 GPU, name: `lora-training`)
- `workflow-template-2gpu.yaml` (2 GPUs, name: `lora-training-2gpu`)
- `workflow-template-4gpu.yaml` (4 GPUs, name: `lora-training-4gpu`)
- `workflow-template-8gpu.yaml` (8 GPUs, name: `lora-training-8gpu`)

They differ only in:
1. `metadata.name`
2. `train-lora.container.env.NUM_GPUS` value
3. `train-lora.container.resources.{requests,limits}` (CPU/memory/GPU count)

**Why four files instead of one parameterized template?** Argo Workflows validates `resources.requests/limits` against a regex **before** substituting `{{workflow.parameters.X}}`. Parameterizing `nvidia.com/gpu`, `cpu`, or `memory` fails at submission with `malformed workflow template`. So: four files, kept in sync. A Go test (`TestEveryValidNumGPUsHasTemplate` in `platform-service/internal/service/training_test.go`) checks that every valid `num_gpus` value maps to a template.

When editing any training environment variable, update **all four** files.

### The auto-caption step

`caption.py` is a separate CLI entrypoint that uses JoyCaption (LLaVA on Llama 3.1 8B) to generate captions. It runs in the same trainer image with a different command. The caption prompt template is keyed off `training_type`; see `caption.py::build_caption_prompt`.

JoyCaption downloads ~16 GB of weights on first run, cached under `/root/.cache/huggingface/` on the pod. That cache is ephemeral per pod, so each caption job pays the download. If cold starts become painful, pre-bake the weights into the image or mount a shared cache volume.

### register.py, the S3 record and the MLflow registry

After training finishes, Argo runs `register.py` with CLI args threaded from the `train-lora` step:

1. Parse the `--source` S3 URI (`s3://.../outputs/{lora_name}/final/`)
2. List the prefix, find the first `.safetensors`, download it to `/models/loras/{lora_name}.safetensors` on the shared model volume
3. Compute `lora_hash` = SHA256 of the safetensors bytes
4. Build the registry record (id, name, trigger_word, base_model, training_type, dataset_id, mlflow_run_id, file_path, file_size_mb, lora_hash, created_at, status, sample_images, training_params, metrics)
5. Upload it to `s3://.../registry/{uuid}.json`
6. If `MLFLOW_TRACKING_URI` is set and `mlflow-run-id` is non-empty, register the model in the MLflow registry via `mlflow.create_external_model()` + `mlflow.register_model()`. Best-effort: logs a WARNING on failure and continues.

The `lora_hash` is the content-addressed identity: it's stable across re-registrations of the same file, so external eval tooling can key results to a specific LoRA regardless of its name or version.

Note that `list_loras` and the UI's LoRA list read the **MLflow** registry. Without MLflow, trained LoRAs still land on the shared volume (and show in `list_all_models`), but not in the LoRA list.

### Checkpointing and resume

Every `checkpointing_steps` (default 500), rank 0 serializes `accelerator` state to `/tmp/output/checkpoint-<step>/` and hands it to an async upload thread that writes it to `s3://.../outputs/{lora_name}/checkpoints/checkpoint-<step>/`. The upload runs in the background so it doesn't block training. On shutdown (success or failure), the main process joins the upload thread and waits for in-flight uploads.

On startup, the orchestrator calls `find_latest_checkpoint_s3()` to look for existing checkpoints for the same `lora_name`. If one exists, it's downloaded to `/tmp/checkpoint/` and restored, and training continues from there.

**Caveat**: resume is lightly tested. It works in the happy path (submit the same `lora_name` twice; the second run picks up from the checkpoint), but edge cases (different `lora_rank`, different base model, schema drift after an `accelerate` bump) may fail silently. If you see odd loss after a resume, delete the checkpoint files from S3 and start fresh.

### Image builds

The trainer image is built from `containers/trainer/Containerfile`. Build and push it to your registry (e.g. `ghcr.io/your-org/comfyui-lora-trainer:<tag>`) and point the WorkflowTemplates at it through the overlay's `images:` entries; see [deploying.md](../deploying.md). `examples/ci-argo/` holds the in-cluster Argo/BuildKit build we used, which pushes the image and commits the new tag to the example overlay. `just push trainer` does the same from a workstation.

Changes to gitops YAML only (env vars, resource limits, parameter defaults) need no image rebuild: the next sync picks them up.

---

## API reference

All paths are on the platform service.

### Dataset endpoints (`platform-service/internal/handlers/api.go`)

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/datasets` | Create new dataset |
| GET | `/api/datasets` | List all datasets |
| GET | `/api/datasets/{id}` | Get one dataset with images |
| DELETE | `/api/datasets/{id}` | Delete dataset |
| POST | `/api/datasets/{id}/upload-urls` | Generate presigned S3 PUT URLs (15 min expiry) |
| POST | `/api/datasets/{id}/caption` | Trigger auto-caption (submits a caption Argo workflow) |
| PUT | `/api/datasets/{id}/images/{image}/caption` | Update one image's caption |

### Training job endpoints

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/training/presets` | List presets and their parameters |
| POST | `/api/training/jobs` | Submit a training job (routes to a WorkflowTemplate variant by num_gpus) |
| GET | `/api/training/jobs` | List all training jobs |
| GET | `/api/training/jobs/{id}` | Get job detail with step list + MLflow links |
| GET | `/api/training/jobs/{id}/metrics` | MLflow metric summary |
| GET | `/api/training/jobs/{id}/checkpoints` | List checkpoints in S3 |
| POST | `/api/training/jobs/{id}/cancel` | Cancel a running job |

### LoRA endpoints

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/loras` | List registered LoRAs (MLflow registry) |
| GET | `/api/loras/{id}` | Get LoRA detail including sample images + training params |
| POST | `/api/loras/upload` | Upload a `.safetensors` directly to `/models/loras/` (512 MB limit), for LoRAs trained elsewhere |
| POST | `/api/loras/promote` | Copy a checkpoint `.safetensors` from S3 to `/models/loras/` |

### MCP tools (training-related subset)

Registered in `platform-service/internal/mcp/tools.go`:

| Tool | Purpose |
|---|---|
| `create_dataset` | Create new training dataset |
| `list_datasets` | List all datasets |
| `get_upload_urls` | Generate presigned S3 PUT URLs for image upload |
| `auto_caption` | Mark a dataset for JoyCaption auto-captioning |
| `update_caption` | Update one image's caption |
| `start_training` | Submit a training job (default `num_gpus=4` for MCP callers) |
| `training_status` | One-shot status check including step phases |
| `training_metrics` | Summary stats (EMA, rolling avg, first/last half means) for loss + lr + system metrics |
| `training_logs` | Tail train-lora pod stdout (default 200 lines) |
| `list_training_jobs` | All recent jobs with status |
| `list_loras` | All registered LoRAs |

---

## Related docs

- **[mlflow.md](mlflow.md)**: MLflow tracking server, what a run looks like, metric forwarding, the model registry, Argo parameter threading, the UI → MLflow link flow, troubleshooting. Read it alongside this guide.
- **[observability.md](observability.md)**: metrics, logs and events for the dispatcher (production inference). A separate concern from MLflow, which is training-specific.
- **[dispatcher.md](dispatcher.md)**: the production inference gateway, which consumes trained LoRAs.
- **[008: library-use trainer](../decisions/008-library-use-trainer-refactor.md)**: the design of the current trainer.
- **[007: diffusers training backend](../decisions/007-diffusers-training-backend.md)**: why we stopped vendoring the diffusers example scripts.
- **[011: LoRA training UX v2](../decisions/011-lora-training-ux-v2.md)**: MLflow as the LoRA registry.
