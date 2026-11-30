# 007: Leaving ai-toolkit, and Why We Stopped Vendoring the Diffusers Example Scripts

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Superseded by [008](008-library-use-trainer-refactor.md). The move off ai-toolkit stands. The vendored-script design this record describes was replaced within a week by a trainer that uses `diffusers`, `peft` and `accelerate` as libraries.
> The original was marked "Implemented (pending Stage 1 validation)". We kept no record of that validation before 008 replaced this design.

## Context

The LoRA trainer originally wrapped ai-toolkit. Three problems pushed a replacement:

1. **Multi-GPU training was broken.** The training DataLoader was never wrapped in a distributed sampler, so under DDP every rank iterated the full dataset: four GPUs did four times the work for one GPU's worth of training. Upstream had not fixed this. `accelerate`'s `prepare(dataloader)` shards the dataset per rank automatically, which is exactly the missing behaviour.
2. **Workarounds were piling up:** a monkey-patched logger to get metrics into MLflow, forced overrides of low-VRAM and compile settings, and string-matching on model names to choose quantization.
3. **New training techniques** reached `diffusers` and `peft` well before they reached the wrapper.

## Decision (first attempt)

Replace ai-toolkit with the official `diffusers` DreamBooth LoRA example scripts for Flux and Qwen-Image, copied into the repo with a few small patches and driven by a pluggable per-model backend class. Keep the trainer's CLI and environment contract identical, so the Argo WorkflowTemplates and the platform service did not change.

## Why we stopped vendoring

Vendoring roughly 2,000 lines per model family looked like the lowest-risk move. It became the main source of breakage:

- Every `diffusers` upgrade meant re-copying and re-patching the scripts.
- Upstream fixes did not reach us until someone re-vendored.
- The scripts are written to run as `__main__` and hide assumptions that only fail at runtime.

[008](008-library-use-trainer-refactor.md) replaced them with about 1,500 lines of our own training loop (dataset, precaching, loss, optimizer, checkpoints) that call the libraries directly. The port credits the Apache-2.0 `diffusers` examples it derives from.

## Lessons that still apply

1. **Let `accelerate` shard the data.** Under DDP, call `accelerator.prepare()` on the DataLoader, or each rank trains on the whole dataset.
2. **Run `torch.compile` before `accelerator.prepare()`.** Compiling after prepare pulls the DDP wrapper into the compiled graph and breaks the all-reduce hooks. Keep compile behind an environment switch (`TORCH_COMPILE`) so it can be turned off without a rebuild.
3. **Example scripts enforce their library version at import.** They call `check_min_version()`, so a script copied from `diffusers` `main` will not import against the latest release. Copy from a released tag and pin the library to that exact tag.
4. **Removing a `__main__` block can break free variables.** The upstream dataset class reads a module-global `args`. Deleting the `__main__` block made the module import cleanly, load a 20B model, and only then fail with `NameError`. Audit any restructuring for module-scope dependencies.
5. **Verify every version pin against the package index before committing.** An unverified, plausible-looking pin for a version that does not exist broke the first build. Check pins against `https://pypi.org/pypi/<pkg>/json`, not against memory or a summary.
6. **CUDA wheel indices and package names move.** A PyTorch CUDA wheel index disappeared within a day, and `pynvml` is deprecated in favour of `nvidia-ml-py`, which provides the same module. Treat index URLs as volatile.

Two smaller decisions carried forward into 008:

- Images without a caption sidecar are skipped with a warning rather than silently trained on the trigger word.
- `register.py` records a SHA-256 of the final `.safetensors` file (`lora_hash`) as a stable, content-addressed identity that external evaluation tools can key on.
