# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""Shared LoRA training loop.

The end-to-end flow that runs the same way for every model family.
Adapters provide model-specific hooks (model loading, prompt encoding,
forward step, target computation, save) and this loop handles
everything else: accelerator setup, LoRA injection, optimizer build,
precaching, the training loop body, MLflow metric forwarding,
checkpointing.

This is the file that replaces the ~795-line ``main()`` of the
vendored Qwen and Flux training scripts. It's ~250 lines because
we deleted everything we don't use (prior preservation, hub push,
MPS support, in-loop validation, final inference, prodigy optimizer)
and pushed the model-specific bits into the adapter classes.

Heavy imports are deferred to ``train()`` so the module passes
``py_compile`` without the ML stack installed.
"""

from __future__ import annotations

import logging
import os
from pathlib import Path
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from accelerate import Accelerator

    from .adapters.base import AdapterInputs, ModelAdapter, LoadedModels

logger = logging.getLogger(__name__)


def train(
    inputs: AdapterInputs,
    adapter: ModelAdapter,
) -> Path:
    """Run one LoRA training job end-to-end. Returns the final safetensors path.

    This is the function the orchestrator calls instead of
    ``backend.run(args)``. It owns the entire training lifecycle:

    1. Build Accelerator
    2. Adapter loads models (transformer + VAE + text encoder + tokenizer + scheduler)
    3. Freeze base, inject LoRA into transformer, optionally torch.compile
    4. Build optimizer (8-bit AdamW from bitsandbytes by default)
    5. Build dataset + dataloader
    6. Precache latents and text embeddings (frees VAE + text encoder)
    7. Build LR scheduler
    8. accelerator.prepare(transformer, optimizer, dataloader, lr_scheduler)
    9. Optionally resume from checkpoint
    10. Training loop:
        - Sample latents from precache
        - Sample noise + flow-matching timesteps
        - Compute noisy_latents
        - adapter.forward_step → model_pred
        - adapter.compute_target → target
        - flow-matching weighted MSE loss
        - backward + clip + step
        - log loss/lr to MLflow (if active_run is set by orchestrator)
        - save checkpoint every N steps
    11. After training: adapter.save_lora → final pytorch_lora_weights.safetensors
    12. accelerator.end_training()

    The MLflow integration is 4 lines inside the loop, gated to
    ``accelerator.is_main_process``. No vendored-script patches, no
    custom tracker subclass, no environment variable plumbing — the
    orchestrator's MLflow run is already active in this thread, so
    ``mlflow.active_run()`` returns it and ``mlflow.log_metric``
    routes to it directly.
    """
    import torch
    from accelerate import Accelerator, DistributedDataParallelKwargs
    from accelerate.utils import ProjectConfiguration, set_seed

    from . import losses as flow_losses
    from . import precache as cache_helpers
    from . import checkpoint as ckpt_helpers
    from .dataset import ImageFolderLoraDataset, collate_fn

    # ---------- 1. Accelerator setup ----------
    logging_dir = inputs.output_dir / "logs"
    project_config = ProjectConfiguration(
        project_dir=str(inputs.output_dir),
        logging_dir=str(logging_dir),
    )
    ddp_kwargs = DistributedDataParallelKwargs(find_unused_parameters=True)
    accelerator = Accelerator(
        gradient_accumulation_steps=inputs.gradient_accumulation_steps,
        mixed_precision=inputs.mixed_precision,
        # log_with intentionally unset — we drive MLflow via direct
        # mlflow.log_metric calls below, gated on is_main_process.
        # No accelerate trackers means no LoggerType validation games.
        project_config=project_config,
        kwargs_handlers=[ddp_kwargs],
    )
    set_seed(42)

    # Enable TF32 on Ampere/Hopper GPUs for ~10% throughput speedup on
    # transformer matmuls and convolutions. The precision loss is
    # negligible for diffusion training; SimpleTuner and the diffusers
    # examples both enable this. Safe to set even on non-Ampere hardware
    # — it's a no-op on older GPUs. See diffusers/examples/dreambooth/
    # train_dreambooth_lora_flux.py:1368-1371.
    if torch.cuda.is_available():
        torch.backends.cuda.matmul.allow_tf32 = True
        torch.backends.cudnn.allow_tf32 = True

    # Resolve weight dtype from mixed_precision setting. This is the dtype
    # that latents, noise, and flow-matching intermediates are cast to
    # during training. Must match the transformer's dtype for correct
    # gradient flow. The reference train_dreambooth_lora_flux.py does
    # this at line 1365.
    weight_dtype = torch.float32
    if inputs.mixed_precision == "fp16":
        weight_dtype = torch.float16
    elif inputs.mixed_precision == "bf16":
        weight_dtype = torch.bfloat16

    logger.info(
        "training: backend=%s variant=%s steps=%d lr=%s rank=%d resolution=%d world_size=%d",
        adapter.name,
        adapter.variant(inputs.base_model),
        inputs.steps,
        inputs.lr,
        inputs.lora_rank,
        inputs.resolution,
        accelerator.num_processes,
    )

    # ---------- 2. Adapter loads models ----------
    models = adapter.load_models(inputs, accelerator)

    # ---------- 3. Freeze base + inject LoRA + cast trainable params ----------
    _freeze_base(models)
    _inject_lora(models.transformer, inputs.lora_rank, adapter.target_modules)

    # Upcast LoRA parameters to fp32 when training in fp16 mixed precision.
    # The base model stays in fp16 (frozen, used only for forward), but the
    # trainable LoRA adapters need fp32 for numerical stability — bf16 is
    # wide enough that this is a no-op for our default mixed_precision="bf16",
    # but safety net for any future fp16 path.
    # See diffusers/training_utils.py::cast_training_params.
    if inputs.mixed_precision == "fp16":
        from diffusers.training_utils import cast_training_params
        cast_training_params(models.transformer, dtype=torch.float32)
        logger.info("Cast trainable LoRA parameters to fp32 for fp16 stability")

    if inputs.gradient_checkpointing:
        models.transformer.enable_gradient_checkpointing()

    if os.environ.get("TORCH_COMPILE", "1") == "1":
        # Must run BEFORE accelerator.prepare; compiling after wraps
        # DDP internals into the compiled graph.
        #
        # Mode is "default" (NOT "reduce-overhead") because reduce-overhead
        # enables CUDA graphs, which capture-and-replay GPU op sequences.
        # BitsAndBytes' quantized Linear layers do
        #   self.bias.data = self.bias.data.to(x.dtype)
        # in their forward (bitsandbytes/nn/modules.py:543) — an in-place
        # mutation that CUDA graphs detect and reject between steps. Run #7
        # of the vendored Qwen path hit this with mode="reduce-overhead" + NF4
        # on step 2. Default mode still does kernel fusion (the actual
        # speedup we care about); reduce-overhead's per-step Python overhead
        # saving is irrelevant for a 20B transformer where each step is
        # multi-second of GPU compute. TORCH_COMPILE_MODE env var lets us
        # experiment with other modes (max-autotune, max-autotune-no-cudagraphs)
        # without a rebuild for jobs we know are safe.
        compile_mode = os.environ.get("TORCH_COMPILE_MODE", "default")
        logger.info("Applying torch.compile(transformer, mode=%r)", compile_mode)
        models.transformer = torch.compile(models.transformer, mode=compile_mode)

    # ---------- 4. Optimizer ----------
    # Use 8-bit AdamW only for quantized models (Qwen NF4) where the
    # VRAM savings are needed. Standard AdamW for everything else —
    # avoids bitsandbytes SM90 kernel crash on H100s.
    use_8bit = inputs.bnb_quantization_config_path is not None
    optimizer = _build_optimizer(models.transformer, inputs.lr, use_8bit=use_8bit)

    # ---------- 5. Dataset + dataloader ----------
    # shuffle=False is intentional. The training loop indexes into
    # `latents_cache[step]` and `embeds_cache[step]` (caches built from
    # this dataloader during precache), and ignores the dataloader's
    # actual batch data via `for step, _ in enumerate(dataloader)`. The
    # caches are populated in dataloader-iteration order, so repeated
    # epochs read the same cache entries in the same order regardless
    # of shuffle. With shuffle=True, the dataloader's batch order would
    # randomize every epoch but the cache reads would NOT — meaning
    # shuffle is a no-op AND the unused batches are wasted I/O work.
    # Setting shuffle=False makes the deterministic cycling behavior
    # explicit and saves a small amount of per-epoch dataloader overhead.
    #
    # If you need actual per-epoch shuffling for better gradient
    # diversity, the right place to add it is by shuffling the cache
    # indices at the top of each epoch loop, not by re-enabling
    # shuffle on the dataloader.
    dataset = ImageFolderLoraDataset(
        dataset_dir=inputs.dataset_dir,
        resolution=inputs.resolution,
        center_crop=True,
        random_flip=False,
    )
    dataloader = torch.utils.data.DataLoader(
        dataset,
        batch_size=1,
        shuffle=False,
        collate_fn=collate_fn,
        num_workers=2,
    )

    # ---------- 6. Precache latents + embeddings ----------
    latents_cache, embeds_cache = cache_helpers.precache_latents_and_embeddings(
        dataloader, adapter, models, accelerator
    )
    keep_vae = inputs.sample_interval > 0 and bool(inputs.sample_prompts)
    cache_helpers.free_models_after_precache(models, keep_vae=keep_vae)
    adapter.cleanup_after_precache()

    # ---------- 7. LR scheduler ----------
    # Cosine schedule with linear warmup. Warmup prevents the first few
    # gradient updates from overshooting on a cold model; cosine decay
    # lets the model settle into a clean minimum toward the end. Warmup
    # is 10% of total steps (clamped to at least 1 step for very short
    # runs). Prior: constant LR with no warmup — fine for very low LRs
    # but unstable at the higher LRs (0.001-0.002) we need with
    # the corrected lora_alpha=1 scaling.
    from diffusers.optimization import get_scheduler
    num_training_steps = inputs.steps * accelerator.num_processes
    num_warmup_steps = max(1, num_training_steps // 10)
    lr_scheduler = get_scheduler(
        "cosine",
        optimizer=optimizer,
        num_warmup_steps=num_warmup_steps,
        num_training_steps=num_training_steps,
    )
    logger.info("LR scheduler: cosine, warmup=%d/%d steps", num_warmup_steps, num_training_steps)

    # ---------- 8. accelerator.prepare ----------
    models.transformer, optimizer, dataloader, lr_scheduler = accelerator.prepare(
        models.transformer, optimizer, dataloader, lr_scheduler
    )

    # ---------- 9. Resume from checkpoint (if any) ----------
    initial_step = 0
    if inputs.resume_checkpoint is not None and inputs.resume_checkpoint.exists():
        initial_step = ckpt_helpers.resume_from_checkpoint(
            accelerator, inputs.resume_checkpoint
        )
        logger.info("Resumed from step %d", initial_step)

    # ---------- 10. Training loop ----------
    global_step = initial_step
    num_epochs = max(1, (inputs.steps + len(dataloader) - 1) // len(dataloader))
    cache_size = len(latents_cache)

    for epoch in range(num_epochs):
        # Shuffle cache indices at each epoch boundary for gradient
        # diversity. Without this, every epoch sees the same images in
        # the same order — fine for 1-2 epochs but reduces gradient
        # diversity on longer runs. The dataloader's shuffle=False is
        # correct (see comment at dataset construction); we shuffle the
        # cache index instead.
        cache_indices = torch.randperm(cache_size).tolist() if epoch > 0 else list(range(cache_size))

        models.transformer.train()
        for step, _ in enumerate(dataloader):
            cache_idx = cache_indices[step % cache_size]
            with accelerator.accumulate(models.transformer):
                # Sample fresh latents from the precached distribution
                raw_latents = latents_cache[cache_idx].sample()
                raw_latents = raw_latents.to(accelerator.device)

                # Normalize latents (Flux: shift/scale, Qwen: mean/std)
                # BEFORE adding noise — this matches the vendored scripts'
                # training loop where normalization happens first.
                #
                # Cast to weight_dtype (bf16 by default) AFTER normalization.
                # The reference train_dreambooth_lora_flux.py:1748 does this
                # explicitly; the prior code kept float32 (raw_latents.dtype)
                # which caused a precision regime mismatch with the bf16
                # transformer, degrading LoRA style learning.
                model_input = adapter.normalize_latents(raw_latents)
                model_input = model_input.to(dtype=weight_dtype)

                prompt_encoding = embeds_cache[cache_idx]

                # Flow-matching forward process on normalized latents.
                #
                # Timestep sampling uses logit_normal (sigmoid) distribution:
                # t = sigmoid(randn()), which concentrates training on
                # intermediate noise levels where style/content features are
                # learned. Uniform ("none") wastes training on extreme
                # timesteps (pure noise and nearly clean) that don't teach
                # style. This matches ai-toolkit's timestep_type="sigmoid"
                # and is standard for Flux LoRA training.
                noise = torch.randn_like(model_input)
                timesteps, sigmas = flow_losses.sample_flow_matching_timesteps(
                    batch_size=model_input.shape[0],
                    noise_scheduler=models.scheduler,
                    weighting_scheme="logit_normal",
                )
                timesteps = timesteps.to(accelerator.device)
                sigmas = flow_losses.get_sigmas(
                    timesteps, models.scheduler, n_dim=model_input.ndim, dtype=model_input.dtype
                )
                noisy_model_input = flow_losses.add_flow_matching_noise(
                    model_input, noise, sigmas
                )

                # Adapter-specific forward call
                model_pred = adapter.forward_step(
                    transformer=models.transformer,
                    noisy_latents=noisy_model_input,
                    timesteps=timesteps,
                    prompt_encoding=prompt_encoding,
                    latent_shape=model_input.shape,
                )

                # Flow-matching target: noise - model_input (on normalized latents)
                target = adapter.compute_target(noise, model_input)

                # Weighted flow-matching loss (same scheme as timestep sampling)
                loss = flow_losses.compute_flow_matching_loss(
                    model_pred=model_pred,
                    target=target,
                    sigmas=sigmas,
                    weighting_scheme="logit_normal",
                )

                accelerator.backward(loss)
                if accelerator.sync_gradients:
                    trainable = [
                        p for p in models.transformer.parameters() if p.requires_grad
                    ]
                    accelerator.clip_grad_norm_(trainable, max_norm=1.0)
                optimizer.step()
                lr_scheduler.step()
                optimizer.zero_grad()

            if accelerator.sync_gradients:
                global_step += 1

                # MLflow metric forwarding — 4 lines, no patches, no subclass.
                # The orchestrator started a run before calling train();
                # mlflow.active_run() returns it via thread-local state.
                if accelerator.is_main_process:
                    _log_metrics_to_mlflow(
                        loss=loss.detach().item(),
                        lr=lr_scheduler.get_last_lr()[0],
                        step=global_step,
                    )

                if (
                    accelerator.is_main_process
                    and global_step % inputs.checkpointing_steps == 0
                ):
                    ckpt_helpers.save_training_checkpoint(
                        accelerator=accelerator,
                        adapter=adapter,
                        transformer=models.transformer,
                        output_dir=inputs.output_dir,
                        global_step=global_step,
                    )

                # Sample image generation for visual progress tracking
                if (
                    accelerator.is_main_process
                    and inputs.sample_interval > 0
                    and inputs.sample_prompts
                    and global_step % inputs.sample_interval == 0
                ):
                    unwrapped = ckpt_helpers.fully_unwrap_model(
                        accelerator, models.transformer
                    )
                    sample_paths = adapter.generate_samples(
                        transformer=unwrapped,
                        prompts=inputs.sample_prompts,
                        output_dir=inputs.output_dir,
                        step=global_step,
                        seed=42,
                    )
                    _log_samples_to_mlflow(sample_paths)

                if global_step >= inputs.steps:
                    break

        if global_step >= inputs.steps:
            break

    # ---------- 11. Final save ----------
    accelerator.wait_for_everyone()
    final_path: Path | None = None
    if accelerator.is_main_process:
        # fully_unwrap_model strips both DDP AND torch.compile wrappers.
        # Without the compile-unwrap, save_lora_weights produces mis-keyed
        # safetensors. See checkpoint.py::fully_unwrap_model docstring.
        unwrapped = ckpt_helpers.fully_unwrap_model(accelerator, models.transformer)
        final_path = adapter.save_lora(unwrapped, inputs.output_dir)
        logger.info("Saved final LoRA to %s", final_path)

    accelerator.end_training()

    if final_path is None:
        # Non-rank-0 path returns the expected canonical name; the
        # orchestrator only reads this on rank 0 anyway.
        final_path = inputs.output_dir / "pytorch_lora_weights.safetensors"
    return final_path


# ---------- internal helpers ----------


def _freeze_base(models: LoadedModels) -> None:
    """Set requires_grad=False on every model that isn't the transformer.

    LoRA training only updates the LoRA adapter weights; the base
    model remains frozen. We freeze before adapter injection so the
    base parameters never accumulate gradients.
    """
    if models.vae is not None:
        models.vae.requires_grad_(False)
    if models.text_encoder is not None:
        models.text_encoder.requires_grad_(False)
    models.transformer.requires_grad_(False)


def _inject_lora(transformer: Any, rank: int, target_modules: list[str]) -> None:
    """Inject a LoRA adapter into the transformer.

    Uses alpha=rank (scaling 1.0) which matches the diffusers reference
    and produces LoRA weights that load correctly in ComfyUI at
    strength=1.0 without any alpha compensation. The alpha=1 convention
    used by some community tools (SimpleTuner, kohya) requires baking
    the scaling into the saved weights or compensating at inference —
    we avoid that complexity.

    Target modules are read from the ModelAdapter subclass's
    ``target_modules`` ClassVar (see adapters/base.py). The values differ
    significantly between architectures — attention-only targets work for
    Qwen-Image but under-fit Flux, which needs feed-forward and
    dual-stream context projection layers as well.
    """
    from peft import LoraConfig

    config = LoraConfig(
        r=rank,
        lora_alpha=rank,
        lora_dropout=0.0,
        init_lora_weights="gaussian",
        target_modules=target_modules,
    )
    transformer.add_adapter(config)
    logger.info("LoRA injected: rank=%d alpha=%d scaling=%.4f modules=%d",
                rank, rank, 1.0, len(target_modules))


def _build_optimizer(transformer: Any, lr: float, use_8bit: bool = False) -> Any:
    """Build an AdamW optimizer for the trainable LoRA parameters.

    Uses standard torch AdamW by default. The 8-bit variant from
    bitsandbytes saves ~2GB optimizer state but has broken CUDA kernels
    on SM90 (H100/Hopper) in bitsandbytes<=0.49.2 — crashes with
    cudaErrorIllegalAddress on the first backward pass. Standard AdamW
    works on all GPU architectures and is fine for Flux (which fits in
    bf16 on A100-40GB). The 8-bit path is kept for Qwen's NF4-quantized
    20B transformer where the VRAM savings are load-bearing.
    """
    trainable = [p for p in transformer.parameters() if p.requires_grad]

    if use_8bit:
        import bitsandbytes as bnb
        logger.info("Optimizer: AdamW8bit (%d trainable params)", sum(p.numel() for p in trainable))
        return bnb.optim.AdamW8bit(
            trainable,
            lr=lr,
            betas=(0.9, 0.999),
            weight_decay=1e-4,
            eps=1e-8,
        )

    import torch
    logger.info("Optimizer: AdamW (%d trainable params)", sum(p.numel() for p in trainable))
    return torch.optim.AdamW(
        trainable,
        lr=lr,
        betas=(0.9, 0.999),
        weight_decay=1e-4,
        eps=1e-8,
    )


def _log_metrics_to_mlflow(loss: float, lr: float, step: int) -> None:
    """Forward training metrics to the orchestrator's active MLflow run.

    Best-effort — an MLflow outage must NOT fail training. The
    orchestrator started the run before calling ``train()``;
    ``mlflow.active_run()`` returns it via Python thread-local state.
    """
    try:
        import mlflow

        if mlflow.active_run() is not None:
            mlflow.log_metric("loss", loss, step=step)
            mlflow.log_metric("lr", lr, step=step)
    except Exception:
        pass


def _log_samples_to_mlflow(sample_paths: list) -> None:
    """Log generated sample images as MLflow artifacts.

    Best-effort — an MLflow outage must not fail training.
    """
    try:
        import mlflow
        from pathlib import Path

        if mlflow.active_run() is not None:
            for path in sample_paths:
                path = Path(path)
                # Preserve the prompt-N subdirectory: log_artifact only keeps
                # the filename, so we include the parent dir in artifact_path.
                # e.g. path=.../samples/prompt-0/step_000100.png
                #   → artifact_path="samples/prompt-0"
                artifact_subpath = f"samples/{path.parent.name}"
                mlflow.log_artifact(str(path), artifact_path=artifact_subpath)
    except Exception:
        pass
