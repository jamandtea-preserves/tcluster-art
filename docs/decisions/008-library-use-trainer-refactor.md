# Design: Library-Use LoRA Trainer Refactor

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. The `trainer/` package with Flux and Qwen-Image adapters is the only training path; the vendored scripts and the `ModelBackend` shim are gone. The temporary `TRAINER_BACKEND` switch in the verification plan below was never added: one commit (c4dddff, 2026-04-15) wired in both adapters and deleted the vendored path.

Depends on: [007-diffusers-training-backend.md](007-diffusers-training-backend.md). Supersedes the vendored-script `ModelBackend` architecture described in 007.

## Overview

Replace the vendored `train_dreambooth_lora_*.py` scripts and the `ModelBackend` abstraction from 007 with a small Python package (`containers/trainer/trainer/`) that uses `diffusers`, `accelerate` and `peft` as **libraries** instead of as integration targets for forked example scripts. The orchestrator, MLflow lifecycle, dataset download, checkpoint upload, distributed self-exec, the `run_training.py` CLI and the Argo WorkflowTemplates stay unchanged. The change is contained inside `containers/trainer/`.

The pivot fits in one sentence: **we own the training loop**. The dataset class, the model loaders, the precaching pass, the forward step, the loss computation, the optimizer construction and the checkpoint format are all our own code (~1500 lines). There is no `if __name__ == "__main__"` block to remove, no module-global `args` to thread through dataset constructors, no auto-detected loader to trick into picking the imagefolder path, no `LoggerType` enum to satisfy with a stub install. The integration boundary between the orchestrator and the upstream example scripts ceases to exist.

**No changes outside `containers/trainer/`.** The platform service, the four `lora-training*` WorkflowTemplates and `caption-template.yaml` are untouched. The `run_training.py` argparse contract and environment-variable contract are preserved, so a new trainer image is a drop-in replacement.

## Context

### Why this refactor happened

After 007 replaced ai-toolkit with vendored diffusers example scripts, a production training bug surfaced **roughly every one to two days**, all with the same structural shape: the boundary between our orchestrator and the vendored scripts leaked in ways that only showed up when training ran end to end against real data on a real GPU. Each fix was small and local; the fact that they kept appearing in the same neighborhood is what justified a structural change rather than another patch.

| # | Bug | Root cause |
|---|---|---|
| 1 | A hallucinated `optimum-quanto` version pin broke the image build at pip resolve time | An LLM-generated version number, not verified against PyPI |
| 2 | Scripts vendored from diffusers `main` called `check_min_version("0.38.0.dev0")`, raising `ImportError` against the pinned `diffusers==0.37.1` | Upstream example scripts enforce their library version at import time; vendoring from `main` is incompatible with a pinned release |
| 3 | Re-vendored from the v0.37.1 tag: `NameError: name 'args' is not defined` inside `DreamBoothDataset.__init__`, about 90s into the pod | Removing the `__main__` block killed a module-level `args` global that downstream classes reference through Python scope resolution |
| 4 | The same `NameError` from a different code path | A `globals()["args"] = args` workaround only fixed direct references |
| 5 | `--report_to none` failed accelerate's `LoggerType` enum check, forcing `--report_to tensorboard` and an unused `tensorboard` pin | accelerate's tracker validation rejects strings outside its enum; tracking can't be disabled without a satellite dependency |
| 6 | `ValueError: --image_column 'image' not found in dataset columns. Dataset columns are: text` at `DreamBoothDataset` construction | `load_dataset(<local dir>)` picks a loader by file-type majority; the directory had more `.txt` sidecars than images, so it chose the **text loader** |

Six bugs in sixteen days. None were bugs in the orchestrator or in `diffusers` itself. **All six were integration-boundary bugs**: they existed because of a shim layer (`common_cli_args` → `parse_args` → the script's internal data plumbing) that depended on the vendored scripts' internal shape.

### Why the refactor solves it

A library-use trainer has **no integration boundary**. The dataset loader, model loader and training loop are ours. The only things imported from `diffusers` are public library APIs: `FluxPipeline.from_pretrained`, `transformer.add_adapter(LoraConfig)`, `compute_density_for_timestep_sampling`, `FluxPipeline.save_lora_weights`. Public APIs are versioned and have backward-compatibility expectations; example-script internals don't.

Of the six bugs:

- **Bugs 2, 3, 4** are structurally impossible: no scripts are vendored, so there is no `check_min_version`, no `__main__` block, no module-global `args`.
- **Bug 5** is structurally impossible: the loop never constructs an `Accelerator` with `log_with=...`; it calls `mlflow.log_metric` directly.
- **Bug 6** is structurally impossible: the loop never calls `load_dataset`; `ImageFolderLoraDataset` walks the directory with PIL and reads sidecars explicitly.
- **Bug 1** isn't solved by the refactor. It's solved by a pinning rule kept from 007: verify every version in `requirements.txt` against `https://pypi.org/pypi/<pkg>/json` before committing.

The refactor removes one specific class of fragility that was costing roughly half a day of debugging per occurrence.

## Goals

1. **Eliminate the vendored-script integration-boundary bug class.**
2. **Reduce maintained code by ~3000 lines net.** Delete ~3800 lines of vendored scripts plus the ~500-line `backends/` shim; add ~1500 lines of focused code under `trainer/`. The deleted code included large dead paths (prior preservation, hub push, in-loop validation, class image generation, MPS support) that were never enabled.
3. **Make adding a model family a localized change.** One new file under `trainer/adapters/<family>.py` plus one import line in `trainer/adapters/__init__.py`. No edits to the shared loop or the orchestrator.
4. **Preserve the platform contract.** The `run_training.py` CLI and the `NUM_GPUS` / `MLFLOW_*` / `ARGO_*` environment contract stay identical.
5. **Stay close to upstream `diffusers` as a library.** New base models that ship in `diffusers` arrive via a new adapter file. New techniques that ship as `diffusers.training_utils` helpers arrive by importing them.
6. **Make MLflow integration trivial.** A few `mlflow.log_metric` calls inside the loop, gated on `accelerator.is_main_process`.

## Non-goals

- **Replacing MLflow.** It remains the experiment tracker.
- **Multi-resolution / aspect-ratio bucketing.** The dataset class trains at one resolution per run. Bucketing, if needed, is a separate dataset class.
- **Model architectures beyond Flux and Qwen-Image.** SDXL, SD3, Flux 2, Wan and others become feasible (one adapter file each) but are follow-ups.
- **Replacing accelerate or peft.** `accelerate.prepare` is the DDP path; `peft.LoraConfig` is the LoRA injection path.
- **Custom quantization.** Qwen-Image NF4 uses `bitsandbytes` through diffusers' standard `BitsAndBytesConfig` integration.
- **Validation or inference during training.** No CLIP/DINO/LPIPS scoring or review UI inside the trainer; the `evals/` harness owns evaluation. The trainer's obligation is a discoverable artifact tagged with its `lora_hash`.
- **Refactoring the orchestrator, MLflow lifecycle, dataset download or distributed self-exec.** The refactor's surface is the call from `orchestrator.py::main` into training, now `trainer.loop.train(inputs, adapter)`.

## Architecture

### Package layout

```
containers/trainer/
├── Containerfile
├── requirements.txt
├── run_training.py          # thin CLI entry point
├── caption.py               # JoyCaption auto-captioning
├── register.py              # lora_hash + registration
├── config.py                # TrainingConfig dataclass
├── orchestrator.py          # calls trainer.loop.train(inputs, adapter)
├── dataset_io.py            # S3 download + sidecar handling
├── checkpoints.py           # async S3 checkpoint upload thread
├── distributed.py           # rank detection + accelerate self-exec
├── mlflow_run.py            # rank-0 MLflow context manager
├── errors.py
└── trainer/                 # the library-use trainer
    ├── __init__.py
    ├── adapters/
    │   ├── __init__.py      # resolve_adapter() registry entry point
    │   ├── base.py          # ModelAdapter ABC + dataclasses
    │   ├── qwen_image.py
    │   └── flux.py
    ├── dataset.py           # ImageFolderLoraDataset (direct PIL loader)
    ├── losses.py            # flow-matching helpers
    ├── precache.py          # VAE latent + text embedding precaching
    ├── checkpoint.py        # accelerator state + LoRA save
    └── loop.py              # the shared training loop
```

### Architectural principles

1. **Pluggable adapters via ABC + registry.** `ModelAdapter` subclasses self-register via a `@register_adapter` decorator, and `resolve_adapter(base_model)` walks the registered list. Adding a model family is one file plus one import.
2. **Public-API-only contract with `diffusers`.** Adapters call `<Pipeline>.from_pretrained`, `transformer.add_adapter`, `<Pipeline>.save_lora_weights`. Nothing is imported from `diffusers` example scripts.
3. **Heavy imports deferred.** Modules under `trainer/` keep `torch`, `diffusers`, `accelerate` and `peft` imports inside function bodies, gated by `TYPE_CHECKING` for static analysis. `trainer/adapters/base.py` and `trainer/loop.py` pass `py_compile` without the ML stack installed, which the Containerfile smoke test relies on.
4. **Stateful adapters.** Per-model state (Qwen's `latents_mean`/`latents_std`, Flux's dual text encoders) lives as instance attributes on the adapter, populated in `load_models`. `LoadedModels` carries only the universal fields (transformer, VAE, text encoder, tokenizer, scheduler). Each run creates a fresh adapter via `resolve_adapter`, so state doesn't leak across runs.
5. **Orchestration separated from training.** The orchestrator never imports `torch`, `diffusers` or `peft`. It calls `trainer.loop.train(inputs, adapter)`. This lets `distributed.maybe_self_exec` re-exec under `accelerate launch` before any CUDA state is built in the parent process.
6. **Platform contract preserved.** `run_training.py`'s CLI and the environment contract are unchanged.

### The `ModelAdapter` ABC

Defined in `trainer/adapters/base.py`:

```python
class ModelAdapter(ABC):
    name: ClassVar[str]              # "qwen_image", "flux"
    description: ClassVar[str]

    @classmethod
    @abstractmethod
    def matches(cls, base_model: str) -> bool: ...

    @abstractmethod
    def variant(self, base_model: str) -> str: ...

    @abstractmethod
    def load_models(
        self,
        inputs: AdapterInputs,
        accelerator: Accelerator,
    ) -> LoadedModels: ...

    @abstractmethod
    def encode_prompt(
        self,
        prompts: list[str],
        models: LoadedModels,
    ) -> PromptEncoding: ...

    @abstractmethod
    def forward_step(
        self,
        transformer: Any,
        noisy_latents: torch.Tensor,
        timesteps: torch.Tensor,
        prompt_encoding: PromptEncoding,
        latent_shape: tuple[int, ...],
    ) -> torch.Tensor: ...

    @abstractmethod
    def compute_target(
        self,
        noise: torch.Tensor,
        latents: torch.Tensor,
    ) -> torch.Tensor: ...

    @abstractmethod
    def save_lora(
        self,
        transformer: Any,
        output_dir: Path,
    ) -> Path: ...
```

- **`matches(base_model)`**: true if this adapter handles the base model string. Accepts both HF hub names (`Qwen/Qwen-Image`) and paths on the shared volume (`/models/checkpoints/qwen-image-2512`).
- **`variant(base_model)`**: a short tag (`"dev"`, `"2512"`, `"base"`) for logging and variant-gated choices.
- **`load_models(inputs, accelerator)`**: loads the transformer, VAE, text encoder, tokenizer and scheduler. Populates `LoadedModels` and per-model instance attributes. Does not call `accelerator.prepare`; the loop owns that.
- **`encode_prompt(prompts, models)`**: encodes a batch of prompts. The `PromptEncoding` fields depend on the family:
  - Qwen-Image: `embeds` + `mask` (single text encoder with attention mask)
  - Flux: `embeds` + `pooled_embeds` (T5 + CLIP)
  - A future SDXL adapter: `embeds` + `pooled_embeds` (CLIP-L + CLIP-G)
- **`forward_step(...)`**: runs the transformer forward pass, owning latent packing/unpacking and model-specific kwargs. Returns a prediction shaped like `noisy_latents`.
- **`compute_target(noise, latents)`**: the flow-matching target, `noise - latents` for both Flux and Qwen; an override point for families with other objectives.
- **`save_lora(transformer, output_dir)`**: writes LoRA weights via `<Pipeline>.save_lora_weights()` and returns the `.safetensors` path.

Supporting dataclasses:

- **`AdapterInputs`** (frozen): the subset of `TrainingConfig` an adapter needs. No S3, MLflow, Argo or cluster state.
- **`LoadedModels`** (mutable): the loaded models, mutable so the loop can swap in a `torch.compile`'d transformer.
- **`PromptEncoding`**: `embeds`, optional `mask`, optional `pooled_embeds`, and an `extras` dict.

The registry rule in `adapters/__init__.py`: register more-specific matchers before more-general ones; first match wins.

### The shared training loop

`trainer/loop.py::train(inputs, adapter)` owns the training lifecycle:

1. **Build `Accelerator`** with gradient accumulation, mixed precision, project config and DDP kwargs. `log_with` is intentionally unset.
2. **Adapter loads models.** `models = adapter.load_models(inputs, accelerator)`.
3. **Freeze base + inject LoRA.** Freeze the VAE, text encoder and transformer, then `transformer.add_adapter(LoraConfig(...))`. Optional gradient checkpointing.
4. **Optional `torch.compile`**, gated on the `TORCH_COMPILE` env var. **Must run before `accelerator.prepare`**: compiling afterwards wraps DDP internals into the compiled graph and breaks all-reduce hooks.
5. **Build optimizer** over the trainable LoRA parameters. As built, standard `torch.optim.AdamW` is the default; `bitsandbytes` `AdamW8bit` is used only for quantized models (Qwen NF4) where the VRAM savings matter. `AdamW8bit` crashed with `cudaErrorIllegalAddress` on SM90 (H100) GPUs in `bitsandbytes<=0.49.2`. Prodigy is intentionally not implemented.
6. **Build dataset and dataloader.** `ImageFolderLoraDataset` pairs each image with its `.txt` sidecar and returns `{"pixel_values": tensor, "prompt": str}`.
7. **Precache latents and text embeddings**, then free the VAE and text encoder (see Precaching).
8. **Build LR scheduler.** `diffusers.optimization.get_scheduler("constant", ...)`, no warmup.
9. **`accelerator.prepare`** the transformer, optimizer, dataloader and scheduler. Under DDP, accelerate's batch-sampler sharding gives each rank a disjoint shard of the dataset, which fixed the multi-GPU data-duplication problem 007 set out to solve.
10. **Optional resume** via `accelerator.load_state`, returning the step to skip to.
11. **Training loop body**, repeated until `global_step >= inputs.steps`:
    - Sample fresh latents from the cached `latent_dist` (`.sample()`), so each pass gets a new sample without re-encoding
    - Read the cached prompt encoding
    - Sample noise and flow-matching timesteps
    - `noisy_latents = (1 - sigma) * latents + sigma * noise`
    - `model_pred = adapter.forward_step(...)`; `target = adapter.compute_target(noise, latents)`
    - Weighted flow-matching loss, `accelerator.backward`, gradient clipping, optimizer step
    - On sync: log loss and LR to MLflow (main process only); save a checkpoint every `checkpointing_steps`
12. **Final save.** `accelerator.wait_for_everyone()`, then rank 0 calls `adapter.save_lora(...)`.
13. **`accelerator.end_training()`.**

The loop is ~250 lines including comments, against ~795 lines in the vendored Qwen script's `main()`. The difference is code never used: prior preservation, hub push, class image generation, in-loop validation, MPS support, the Prodigy path, and flag handling for features never enabled.

### Direct image dataset

`ImageFolderLoraDataset` (~60 lines in `trainer/dataset.py`) walks the dataset directory, pairs each image with its `.txt` sidecar, applies torchvision transforms (resize the shorter edge to `resolution`, optional center crop, normalize to `[-1, 1]`), and returns `{"pixel_values": tensor, "prompt": str}`.

**Why not `datasets.load_dataset`.** Bug 6 above: HuggingFace `datasets` auto-detects the loader by counting file types, and a directory with more `.txt` sidecars than images got the text loader. Owning both the dataset format and the loader removes the question. Images without a matching sidecar, and empty sidecars, are skipped at construction with a warning rather than silently falling back to a trigger-only prompt.

### Flow-matching helpers

`trainer/losses.py`, shared by Flux, Qwen and any future flow-matching family:

- **`sample_flow_matching_timesteps`** uses `diffusers.training_utils.compute_density_for_timestep_sampling` (weighting schemes `none`, `logit_normal`, `mode`, `cosmap`, `sigma_sqrt`). Returns `(timesteps, sigmas)`.
- **`get_sigmas`** looks up per-timestep sigmas from the scheduler's discrete schedule. **Reimplemented locally** (~10 lines) because the upstream equivalent exists only as a local copy inside each example script.
- **`add_flow_matching_noise`** computes `(1 - sigma) * latents + sigma * noise`.
- **`compute_flow_matching_loss`** applies `diffusers.training_utils.compute_loss_weighting_for_sd3`, then a weighted squared error reduced to a scalar.

The rule for "import from `diffusers.training_utils`" versus "reimplement": import helpers with a documented public signature; reimplement helpers that only exist inside `examples/` scripts.

### Precaching

`trainer/precache.py::precache_latents_and_embeddings` walks the dataloader once, encoding pixel values through the VAE into a `latent_dist` and prompts through `adapter.encode_prompt`. Both caches are plain lists indexed by step.

1. After `load_models`, the VAE and text encoder are in VRAM.
2. Precaching runs once; latent distributions and prompt embeddings move to CPU.
3. `free_models_after_precache(models)` moves the VAE and text encoder to CPU, drops the references, and calls `gc.collect()`, `torch.cuda.empty_cache()` and `accelerate.utils.release_memory`.
4. From then on, the only model in VRAM is the transformer, leaving headroom for optimizer state and activations.

On Qwen-Image (20B transformer plus the VAE and the Qwen2.5-VL text encoder) this frees roughly **6-8 GB of VRAM**, the difference between fitting on a 40 GB GPU and running out of memory. CPU cost for a 20-image dataset at 1024x1024 is ~140 MB. Latents are cached as distributions rather than sampled tensors, so each pass gets a fresh sample.

### MLflow integration

```python
def _log_metrics_to_mlflow(loss: float, lr: float, step: int) -> None:
    try:
        import mlflow
        if mlflow.active_run() is not None:
            mlflow.log_metric("loss", loss, step=step)
            mlflow.log_metric("lr", lr, step=step)
    except Exception:
        pass
```

This works because the orchestrator's `MLflowRun` context manager has already called `mlflow.start_run()` in the same thread before invoking `trainer.loop.train()`; MLflow's `active_run` is thread-local. No environment plumbing, no run-id reuse, no subclassed `MLflowTracker`. 007 had proposed an `OrchestratorOwnedMLflowTracker` subclass to remove its inline patch; this refactor makes that unnecessary, and the `tensorboard` stub pin goes away with it.

## Pinned dependencies

As of this snapshot (`containers/trainer/requirements.txt` and the Containerfile):

**PyTorch stack** (from the cu129 wheel index, not PyPI):
```
torch==2.11.0
torchvision==0.26.0
torchaudio==2.11.0
# --index-url https://download.pytorch.org/whl/cu129
```

**HuggingFace core**:
```
accelerate==1.13.0
diffusers==0.37.1
peft==0.19.1
transformers==5.5.4
safetensors==0.7.0
sentencepiece==0.2.1
```

**Images**: `pillow==12.2.0`. `datasets` is no longer needed by the trainer.

**Quantization**:
```
bitsandbytes==0.49.2      (NF4 quantization + AdamW8bit for quantized models)
optimum-quanto==0.2.7     (fallback, not currently used)
torchao==0.17.0
```

**Observability**: `mlflow-skinny==3.11.1`, `psutil==7.2.2`, `nvidia-ml-py==13.595.45`. No `tensorboard`.

**S3**: `boto3`.

Pinning rule: verify every version against `https://pypi.org/pypi/<pkg>/json` before committing. Bug 1 above is the cautionary case.

## Verification plan (not carried out as written)

This section is the plan as written on 2026-04-14. It was not followed. The `TRAINER_BACKEND` switch never existed in code: on 2026-04-15 one commit (c4dddff) implemented both adapters, pointed the orchestrator at the new loop and deleted the vendored scripts and `backends/`. We have no record of the side-by-side gate in step 3 being run, or of a stable period on the old path.

The plan called for a temporary `TRAINER_BACKEND` switch so both paths could run side by side on the same dataset and hyperparameters:

1. **Container build + smoke test** (no GPU): import `trainer.adapters` and call `resolve_adapter()` for each registered family, catching registration-order bugs at build time. The test imports only adapter modules, not `trainer.loop.train`, because the loop pulls in CUDA-bound packages.
2. **Baseline** on the old path, then **the same run** on the new path, for Qwen-Image and then Flux, at a small step count with a ~20-image dataset. Pass criteria for each: training completes; MLflow has per-step `loss` and `lr`, trending down; a final `pytorch_lora_weights.safetensors` lands in object storage; the `lora_hash` tag is on both the run and the registered model version; the LoRA loads in ComfyUI via `LoraLoader` and responds to its trigger word.
3. **Side-by-side gate**: loss curves within roughly ±10% at every step (a systematic offset means the loss computation is off; a divergent shape means a deeper loop bug); final file sizes matching within a few bytes (a mismatch means the LoRA target modules differ); and human review of 8-12 matched-seed samples from each LoRA, where the new path had to be indistinguishable or better.
4. **Flip the default**, keep the old path as an opt-out for a stable period, then **delete** `backends/`, `vendored/` and the switch.

The same approach works for adding a new adapter: smoke test, a short run with the pass criteria above, and a matched-seed review against a known-good LoRA.

## Risks and mitigations

1. **Subtle correctness bugs in the loop** (high). Flow-matching math (timestep sampling, sigma indexing, noisy latents, loss weighting) can be wrong without crashing, producing degraded LoRAs while the loss looks plausible. *Mitigation*: the side-by-side gate: loss curves catch gross errors; matched-seed visual review catches subtle ones.
2. **Adapter API drift** (medium). The 6-method ABC was designed against two flow-matching transformers. Other families may need extra hooks (e.g., SDXL's added conditioning, non-standard latent preparation). *Mitigation*: add methods with sensible base-class defaults so existing adapters don't break.
3. **Per-model state on adapter instances** (low). Readers may expect ABCs to be stateless. *Mitigation*: documented in the ABC docstring; a fresh adapter per run.
4. **Loss of upstream improvements** (low). New diffusers techniques must be integrated by hand rather than arriving with a re-vendored script. *Mitigation*: the vendored path needed the same work, and the reused `diffusers.training_utils` helpers update automatically with the diffusers pin.
5. **Checkpoint format change** (expected). Old-path checkpoints embedded LoRA weights via `register_save_state_pre_hook`; the new path writes `pytorch_lora_weights.safetensors` next to the accelerator state. Resume worked only within one path during the migration.
6. **Checkpoint redundancy** (low). Every checkpoint saves both the accelerator state (for resume) and a standalone LoRA (so every checkpoint is usable), about 5 MB extra each, small next to the optimizer state.

## Not resolved by this refactor

- **A `torchao` deprecation warning** at trainer startup. Cosmetic.
- **PEFT → ComfyUI LoRA key-format compatibility.** The saved format comes from `<Pipeline>.save_lora_weights()` as before; a post-save key rewriter remains the mitigation if a load fails.
- **The Qwen NF4 × bf16 × 8-bit Adam interaction.** Same dependencies and numerics as before.

## References

- **Predecessor design**: [007-diffusers-training-backend.md](007-diffusers-training-backend.md)
- **Earlier predecessor**: [003-lora-training.md](003-lora-training.md) (the ai-toolkit-era design)
- **Evaluation**: the `evals/` harness keys results on `lora_hash`
- **Architectural inspiration** (conceptually borrowed, no code copied): SimpleTuner's trainer, which uses the same library-use pattern at much larger scope (bucketing, validation, eval prompts)
- **Upstream helpers reused**: `diffusers.training_utils.compute_density_for_timestep_sampling`, `diffusers.training_utils.compute_loss_weighting_for_sd3`, `diffusers.optimization.get_scheduler`, `accelerate.Accelerator`, `accelerate.utils.release_memory`, `peft.LoraConfig`, `bitsandbytes.optim.AdamW8bit`
- **Attribution**: parts of the training math follow the HuggingFace diffusers DreamBooth LoRA example scripts (Apache-2.0); see `NOTICE`.
