# Design: LoRA Training UX v2

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Landed: experiment-per-LoRA, the Train / Jobs / LoRAs sub-tabs, the MLflow-backed LoRA list and artifact proxy, sample images during training, promote-to-shared-volume, and Clone & Edit. Not built: checkpoints logged as MLflow artifacts (A2), the stage-transition UI, LoRA deletion, and removal of the S3 JSON registry write.

**Depends on**: [008-library-use-trainer-refactor.md](008-library-use-trainer-refactor.md)
**Supersedes**: the dashboard proposals of an earlier, unpublished LoRA-trainer UX note (referred to below as "the earlier proposal")

## Context

An earlier note proposed 13 incremental improvements to the LoRA training dashboard. We shipped 8 of them and hit structural UX issues:

- **Page doesn't scale**: 15+ LoRAs and growing job list. Inline details appended at bottom, far from the clicked card.
- **Refresh clobbers state**: 5s `refreshActiveTab` re-renders the entire DOM. Expanded detail views, sparklines, and user scroll position are all destroyed.
- **Missing data on running jobs**: Job metadata (base_model, lora_name, MLflow link) wasn't populated until after completion.
- **No evaluation flow**: Training produces one final checkpoint. The training user needs the last 3-4 to compare visually in ComfyUI before committing.
- **Dashboard tries to be everything**: Instead of leveraging MLflow for experiment tracking and comparison, the dashboard rebuilds these capabilities poorly.
- **Two parallel registries**: S3 JSON registry (`registry/{uuid}.json`) is the dashboard's source of truth, MLflow model registry is a best-effort dual-write. Sample images in the S3 registry are stored as `s3://` URIs that break presigning.

This doc proposes a v2 LoRA training UX redesign based on a survey of existing tools (OneTrainer, CivitAI, W&B) and feedback from the primary training user.

## Primary User

**The training user** is an ML-adjacent technical user who has used OneTrainer and ai-toolkit. They understand LoRA concepts (rank, LR, steps) and want knobs, feedback, and iteration speed. They are not the end consumer of the LoRAs — **the art lead** evaluates the visual output.

The dashboard should serve the training user's iteration loop:

```
configure -> train -> monitor -> evaluate -> pick best -> use in ComfyUI -> repeat
```

## Design Principles

1. **The dashboard is a control plane, not a tracking tool.** Show headlines inline. Link to MLflow for deep dives. Don't replicate MLflow's charts, comparison views, or artifact browser.

2. **MLflow is the single source of truth.** Experiments, runs, model versions, artifacts, and stages all live in MLflow. The dashboard reads from MLflow APIs. The S3 JSON registry is eliminated.

3. **The iteration loop is the product.** Every UX decision should be measured against: does this make configure-train-evaluate-iterate faster?

4. **Progressive disclosure.** Novice defaults that work out of the box. Power-user knobs that don't clutter the default view.

## Architecture: MLflow as the Backbone

### Current state (two registries)

```
Training Run
  ├─ S3 registry:    registry/{uuid}.json (dashboard source of truth)
  │   └─ sample_images: ["s3://bucket/outputs/name/samples/..."]  ← BROKEN presigning
  │   └─ training_params, metrics, lora_hash, etc.
  │
  └─ MLflow registry: create_external_model + register_model (best-effort dual-write)
      └─ Model "my-style" → version 1, 2, 3...
      └─ Tags: base_model, trigger_word, lora_hash
```

**Problems**: Two sources of truth. S3 registry has custom schema for sample images but the presigning is broken. MLflow registry has versioning and stages but is treated as secondary. Dashboard can't use MLflow's comparison, artifact browsing, or stage management.

### Proposed state (MLflow as single registry)

```
MLflow Experiment: "lora/my-style"
  ├─ Run 1 (1111aaaa...)
  │   ├─ Params: base_model, trigger_word, steps, lr, rank, ...
  │   ├─ Metrics: loss (per-step), lr (per-step)
  │   ├─ Artifacts:
  │   │   ├─ lora/pytorch_lora_weights.safetensors  (final)
  │   │   ├─ checkpoints/step-500/pytorch_lora_weights.safetensors
  │   │   ├─ checkpoints/step-1000/pytorch_lora_weights.safetensors
  │   │   ├─ samples/step_000500.png
  │   │   ├─ samples/step_001000.png
  │   │   └─ metadata.jsonl
  │   └─ Tags: argo_workflow_name, dataset_id, lora_hash, ...
  │
  └─ Run 2 (2222bbbb...)
      └─ ...

MLflow Model Registry: "my-style"
  ├─ Version 1 → run_id=1111aaaa, stage=Archived
  ├─ Version 2 → run_id=2222bbbb, stage=Production
  └─ Tags: base_model, trigger_word
```

**Dashboard reads from**:
- `GET /mlflow/registered-models/search` → LoRA list (grouped by name, versioned)
- `GET /mlflow/model-versions/search?filter=name='my-style'` → version history
- `GET /mlflow/runs/get?run_id=X` → run params, metrics, tags
- `GET /mlflow/artifacts/list?run_id=X&path=samples` → sample images
- `GET /get-artifact?run_id=X&path=samples/step_001000.png` → download sample image
- `GET /mlflow/artifacts/list?run_id=X&path=checkpoints` → checkpoint listing
- `POST /mlflow/model-versions/transition-stage` → promote to Production

**What the S3 JSON registry did that MLflow now covers**:

| S3 registry field | MLflow equivalent |
|---|---|
| `name` | RegisteredModel.name |
| `trigger_word` | Model tag or run param |
| `base_model` | Model tag or run param |
| `training_type` | Run param |
| `dataset_id` | Run tag |
| `lora_hash` | ModelVersion tag |
| `file_path` | Derived from the shared-volume path convention |
| `file_size_mb` | Computable from artifact |
| `sample_images` | Run artifacts under `samples/` |
| `training_params` | Run params |
| `metrics` | Run metrics |
| `created_at` | ModelVersion.creation_timestamp |

**What goes away**:
- `registry/{uuid}.json` files in S3
- `LoRAService` in `platform-service/internal/service/lora.go` (reads from MLflow instead)
- The broken `s3://` URI presigning for sample images
- Dual-write logic in `register.py`

### MLflow REST API surface needed

The platform-service's Go `mlflow.Client` needs these additional methods:

```go
// Model Registry
SearchRegisteredModels(ctx, filter string) ([]RegisteredModel, error)
GetRegisteredModel(ctx, name string) (*RegisteredModel, error)
SearchModelVersions(ctx, filter string) ([]ModelVersion, error)
TransitionModelVersionStage(ctx, name, version, stage string) error

// Artifacts
ListArtifacts(ctx, runID, path string) ([]ArtifactInfo, error)
GetArtifactDownloadURL(ctx, runID, path string) (string, error)
// Note: MLflow serves artifacts directly via GET /get-artifact?run_id=X&path=Y
// The platform-service can proxy these or redirect to the MLflow server
```

Key data structures from MLflow's API:

```go
type RegisteredModel struct {
    Name              string
    Description       string
    CreationTimestamp  int64
    LastUpdatedTs     int64
    LatestVersions    []ModelVersion
    Tags              map[string]string
    Aliases           map[string]string  // alias -> version
}

type ModelVersion struct {
    Name              string
    Version           string
    CreationTimestamp  int64
    CurrentStage      string  // None, Staging, Production, Archived
    Source            string  // artifact URI
    RunID             string
    Status            string  // READY, PENDING_REGISTRATION, FAILED_REGISTRATION
    Tags              map[string]string
    Aliases           []string
}

type ArtifactInfo struct {
    Path     string
    IsDir    bool
    FileSize int64
}
```

## Architecture Changes

### A1. MLflow experiment-per-LoRA

**Current**: All runs land in one `lora-training` experiment.
**Proposed**: Each LoRA name gets its own experiment: `lora/{output_name}`.

```python
# In mlflow_run.py
mlflow.set_experiment(f"lora/{config.output_name}")
```

**Why**: MLflow's experiment page gives free run comparison, overlaid loss curves, and parameter diff tables. With one experiment per LoRA identity, the training user opens the `lora/my-style` experiment in MLflow and sees all their attempts — no filtering needed. The dashboard links directly to this experiment page.

**Migration**: Existing runs stay in `lora-training`. New runs go to `lora/{name}`. No data loss.

### A2. Log checkpoints as MLflow artifacts

**Current**: Checkpoints uploaded to S3 by the async checkpoint uploader. Only the final safetensors is logged to MLflow.
**Proposed**: Also log each checkpoint's `pytorch_lora_weights.safetensors` as an MLflow artifact.

```python
# In the checkpoint save logic (trainer/checkpoint.py or the uploader)
if mlflow.active_run() is not None:
    mlflow.log_artifact(
        str(safetensors_path),
        artifact_path=f"checkpoints/step-{step}"
    )
```

**Why**: Makes checkpoints browsable in MLflow's Artifacts tab. The dashboard reads checkpoints from MLflow's `artifacts/list` API instead of doing custom S3 listing. Checkpoints are tied to the run that produced them.

**S3 checkpoint upload continues** — it's needed for resume-on-preemption. MLflow artifacts are the *browsing* layer; S3 is the *storage* layer.

### A3. Sample image generation during training

Generate a sample image every N steps using a configured prompt + seed. Log as MLflow artifact.

```python
if global_step % sample_interval == 0 and accelerator.is_main_process:
    with torch.inference_mode():
        sample = generate_sample(
            transformer=unwrap(models.transformer),
            prompt=sample_prompt,  # from AdapterInputs
            seed=42,
        )
    sample_path = inputs.output_dir / f"samples/step_{global_step:06d}.png"
    sample_path.parent.mkdir(parents=True, exist_ok=True)
    sample.save(sample_path)
    if mlflow.active_run() is not None:
        mlflow.log_artifact(str(sample_path), artifact_path="samples")
```

**Configuration** — two new advanced params:

- `sample_prompts` — list of prompts to generate at each interval. Default: `["{trigger_word}"]`. The training user can add specific test prompts like `"mystyle, a portrait of a woman in a red dress"`. Multiple prompts generate multiple images per interval, organized by prompt index in the artifact path.
- `sample_interval` — how often in steps (default 500, 0 to disable). Presets can set this: `character-quick` might use 250 (fewer total steps), `character-quality` might use 500.

**Artifact organization with multiple prompts**:
```
samples/
├── prompt-0/           ("mystyle")
│   ├── step_000500.png
│   ├── step_001000.png
│   └── step_001500.png
├── prompt-1/           ("mystyle, portrait of a woman...")
│   ├── step_000500.png
│   ├── step_001000.png
│   └── step_001500.png
└── prompts.json        (maps prompt index to prompt text)
```

**Where viewed**:
- In the dashboard job card: latest sample image shown inline (proxied through platform-service via MLflow `/get-artifact`)
- In MLflow: full timeline of all samples in the Artifacts tab, organized by prompt
- Both are the same data — MLflow is the store, the dashboard surfaces the latest

**Cost**: ~10s per prompt per sample on A100 for Qwen at 1024x1024. With 2 prompts at 500-step intervals on a 2500-step run: 100s overhead (~6%). Acceptable tradeoff for the visibility it provides.

**Implementation note**: Sample generation requires building an inference pipeline from the transformer + LoRA. For Qwen-Image this means `QwenImagePipeline` with the current LoRA loaded. This is adapter-specific — add a `generate_sample(transformer, prompts, seed)` method to `ModelAdapter`. The pipeline can be built once and reused for all sample intervals (it's the same model, just different LoRA weights each time).

### A4. Migrate dashboard to read from MLflow model registry

**Phase 1** (keep dual-write, read from MLflow):
- Add MLflow model registry methods to the Go client
- New `LoRAService` reads from `GET /mlflow/registered-models/search` instead of S3 `registry/` prefix
- Model versions come from `GET /mlflow/model-versions/search`
- Sample images come from `GET /mlflow/artifacts/list` + artifact download proxy
- Keep S3 JSON registry write for backward compatibility during transition

**Phase 2** (remove S3 JSON registry):
- Remove `registry/{uuid}.json` write from `register.py`
- Remove S3 registry code from `LoRAService`
- All LoRA data flows through MLflow

### A5. Promote checkpoints to the shared models volume

New platform-service endpoint to copy a checkpoint from S3 to the shared models volume for use in ComfyUI.

```
POST /api/loras/promote
{
  "run_id": "1111aaaa...",
  "checkpoint_path": "checkpoints/step-750/pytorch_lora_weights.safetensors",
  "lora_name": "my-style-step-750"
}
```

**Flow**:
1. The training user trains `my-style` (1000 steps)
2. Sees sample images at steps 500, 750, 1000 in MLflow / dashboard
3. Step 750 looks best — step 1000 is overbaked
4. In the dashboard, clicks "Use in ComfyUI" on the step-750 checkpoint
5. Platform resolves the artifact's S3 path via MLflow, copies to the shared volume as `my-style-step-750.safetensors`
6. The training user loads it in ComfyUI's LoRA picker

### A6. Model version stages for production gating

Use MLflow's built-in stages to manage which LoRA version is "active":

- **None** — just trained, not evaluated yet
- **Staging** — promoted to the shared volume for testing in ComfyUI
- **Production** — the chosen version, the one that should be used
- **Archived** — superseded by a newer version

Dashboard shows stage badges on LoRA versions. "Mark as Production" button triggers `POST /mlflow/model-versions/transition-stage`.

Future: ComfyUI pool startup could query MLflow for Production-stage models and auto-load them.

## Dashboard Layout Redesign

### L1. Sub-tabs within LoRA Training

Replace the current overloaded single view with sub-tabs:

```
[Instances] [Datasets] [LoRA Training                    ] [Models]
                        [Train] [Jobs] [LoRAs]
```

**Train sub-tab**: The training form (presets, params, submit). This is what's there now.
**Jobs sub-tab**: Running + recent job cards with sparklines, ETA, sample preview. Expand in-place for detail.
**LoRAs sub-tab**: Trained LoRAs grouped by name. Version history, checkpoints, sample images, promote/delete actions.

### L2. Preserve UI state across refreshes

**Current**: `setInterval(refreshActiveTab, 5000)` re-renders everything.
**Proposed**: Separate data fetching from DOM rendering.

- Fetch data on interval (keep the 5s poll)
- Compare with previous state
- Only update changed elements (status dots, sparkline data, ETA)
- Never destroy user-expanded detail views
- Track expanded/selected state in module-level variables

This is the foundational fix that makes everything else work.

### L3. Job cards expand in-place

**Current**: Clicking a job card appends detail at the bottom of the list.
**Proposed**: Job cards expand inline to show detail below the clicked card. Only one card expanded at a time. Clicking again or clicking another card collapses it.

Expanded view shows:
- Status, base model, preset, started/finished times
- System metrics panel (GPU util, memory, power)
- Latest sample image (from MLflow artifacts)
- MLflow run link
- Checkpoints with "Use in ComfyUI" buttons

### L4. LoRA detail panel (LoRAs sub-tab)

When clicking a LoRA:
- Name, trigger word, base model, hash, stage badge
- Latest version's loss curve sparkline
- Sample images from the latest run (from MLflow artifacts)
- **Download button** for the final safetensors
- **Checkpoints section**: List with sample image at each step + "Use in ComfyUI" button
- **Version history**: List of versions with dates, stages. Link to MLflow experiment for full comparison.
- **Clone & Retrain** button (pre-fills the training form)
- **Delete** button with confirmation

### L5. Artifact access: proxy for viewing, S3 presign for downloading

MLflow is configured with artifact proxying (`mlflow-artifacts:/` URIs). It downloads from S3 internally and re-serves to clients — no presigned URL support for downloads. The dashboard can't reach MLflow directly (internal cluster service).

**Two access patterns:**

1. **Viewing (sample images, small files)**: Platform-service proxies MLflow's `/get-artifact` endpoint. Images are <1MB; proxying latency is negligible.
   ```
   GET /api/mlflow/artifacts?run_id=X&path=samples/step_000500.png
   → platform-service proxies to MLflow /get-artifact
   ```

2. **Downloading (safetensors, large files)**: Platform-service generates presigned S3 URLs directly. We know the S3 paths from our own checkpoint uploader (`outputs/{name}/checkpoints/...`) and registration (`outputs/{name}/final/...`). No MLflow involvement needed.
   ```
   GET /api/training/jobs/{id}/checkpoints → returns presigned S3 download URLs (existing)
   GET /api/loras/{id}/download → presigned S3 URL for final safetensors (new)
   ```

## Training Form Improvements

### T1. Clone & Edit (from the earlier proposal)

"Clone & Edit" button on job cards and LoRA detail. Pre-fills the training form from a previous run's parameters (read from MLflow run params). Auto-increments the LoRA name: `my-style` → `my-style-v2`.

### T2. Preset-aware placeholders (from the earlier proposal)

When a preset other than `custom` is selected, show the preset's values as placeholders in the advanced parameter fields. Any user override is visually flagged.

### T3. Additional advanced parameters

Expose in the advanced section:
- `sample_interval` — steps between sample image generation (default 500, 0 to disable)
- `sample_prompts` — list of prompts for sample generation (default: trigger word). UI: text area with one prompt per line, or a dynamic list with add/remove buttons.
- `checkpointing_steps` — interval between checkpoint saves (default 500)

These map to new fields on `AdapterInputs` and workflow template parameters. Presets can set default values for `sample_interval`. The `sample_prompts` field is passed as a JSON-encoded string in the Argo workflow parameter (Argo params are strings).

## Implementation Phases

The original left every box below unchecked. The `[x]` marks were added for publication after a check against the code, not at the time the work was done.

Checked items exist in the code at the snapshot; unchecked items were not verified or not built.

### Phase 1: MLflow Foundation + UI Stability

- [x] A1: MLflow experiment-per-LoRA (`mlflow_run.py` change — 1 line)
- [ ] L2: Preserve UI state across refreshes (`main.js` rewrite of refresh logic)
- [ ] L3: Job cards expand in-place (`main.js` + `style.css`)
- [x] L1: Sub-tabs within LoRA Training tab (`index.html` + `main.js`)
- [ ] Fix broken sample image presigning (strip `s3://bucket/` prefix in `lora.go`)

### Phase 2: MLflow Registry Migration

- [x] A4: Extend MLflow Go client with model registry + artifacts APIs
- [x] A4: Migrate `LoRAService` to read from MLflow model registry
- [x] L5: Artifact proxy endpoint for dashboard image/file access
- [ ] L4: LoRA detail panel reading from MLflow (versions, artifacts, stages)
- [ ] A6: Stage management UI (mark as Staging/Production)

### Phase 3: Evaluation Flow

- [x] A3: Sample image generation during training (`trainer/loop.py` + adapter method)
- [ ] A2: Log checkpoints as MLflow artifacts
- [x] A5: Promote checkpoint to shared volume endpoint
- [x] T3: Additional advanced parameters (sample_interval, sample_prompt, checkpointing_steps)
- [x] T1: Clone & Edit button

### Phase 4: Polish + Cleanup

- [ ] Remove S3 JSON registry write from `register.py`
- [ ] Remove S3 registry code from `LoRAService`
- [ ] T2: Preset-aware placeholders
- [ ] LoRA deletion (remove from the shared volume + archive in MLflow)
- [ ] M3: Log effective_batch_size + metadata.jsonl as artifacts

### Phase 5: Deferred

- [ ] M1: Filtered search UI (largely covered by MLflow experiment-per-LoRA)
- [ ] P12: Run comparison view (covered by MLflow experiment page — just link to it)
- [ ] ComfyUI pool auto-loading Production-stage LoRAs
- [ ] Sweep-style multi-training submission

## Resolved Decisions

1. **Sample image generation**: Inline in the training loop, gated on `sample_interval > 0`. Start here; if the ~10s pause per prompt is problematic, move to a separate thread later.

2. **Checkpoint naming on the shared volume**: Step numbers (`my-style-step-750.safetensors`). More informative in ComfyUI's LoRA dropdown. We don't have a reliable "version" concept independent of the step number.

3. **MLflow experiment naming**: `lora/{name}` — the `/` creates visual hierarchy in MLflow's sidebar.

4. **Artifact access**: Hybrid approach (confirmed via MLflow source research). MLflow uses `mlflow-artifacts:/` URIs and proxies all downloads through the server — no presigned URL support. Platform-service proxies MLflow's `/get-artifact` for viewing sample images (small). For safetensors downloads, platform-service generates S3 presigned URLs directly (we know the S3 paths from our own upload logic).

5. **Sub-tabs**: Sub-tabs within "LoRA Training" (`[Train] [Jobs] [LoRAs]`). L2 (preserve UI state across refreshes) is a hard prerequisite — sub-tabs are useless if clicking a job and switching back clobbers your selection.

6. **Multiple sample prompts**: Yes, from the start. List of prompts, organized by index in artifact paths.

## Open Questions

1. **Migration of existing LoRAs**: RESOLVED. Cleaned up 14 test/SDXL LoRAs from S3 registry. 2 real LoRAs remain (for example `mystyle-v1`, both Qwen) — already in MLflow model registry. No migration script needed. New runs go forward with `lora/{name}` experiments and MLflow as primary registry.

2. **Sample generation cost**: The 10s estimate per prompt is from the vendored scripts' validation step on A100. Need to benchmark actual cost with the library-use path — it may be faster or slower depending on torch.compile state and whether the inference pipeline reuses the compiled graph.

3. **Cleanup of promoted checkpoints**: When the training user promotes `my-style-step-750` to the shared volume and later decides `my-style-step-500` was better, who cleans up the old one? Options: (a) manual deletion via dashboard, (b) auto-cleanup when a new version is marked Production, (c) leave it and let the volume grow. Start with (a) since we're adding LoRA deletion anyway.
