# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""VAE latent + text embedding precaching.

Pre-encodes every dataset image through the VAE and every caption
through the text encoder ONCE, before training starts. Stores the
results in lists indexed by step. The training loop then reads from
the caches instead of re-encoding on every step.

Why this matters:

* The VAE and text encoder are large (~2-4 GB each for Qwen-Image)
  and we don't update them — they're frozen for LoRA training. Keeping
  them in VRAM during training wastes memory that the transformer +
  optimizer state could use.
* After precaching, both can be deleted from VRAM (and from Python
  refs) and ``free_memory()`` reclaims the space. The vendored Qwen
  script does this at lines 1369-1376.
* Net effect: the training step memory budget is dominated by the
  transformer (the only model with gradients), the optimizer state,
  and the activations. Frees ~6-8 GB on Qwen for activation memory.

This module is adapter-agnostic: it calls ``adapter.encode_prompt``
to encode captions in batches, and uses the VAE that the adapter
loaded. Per-model differences (Qwen normalizes latents with
``latents_mean``/``latents_std``, Flux doesn't) are handled inside
the adapter's ``forward_step`` method, not here — we cache the raw
``latent_dist`` distributions so the adapter can call ``.sample()``
and apply its own normalization at training time.

Heavy imports (``torch``, ``tqdm``) deferred to function bodies.
"""

from __future__ import annotations

import logging
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    import torch

    from .adapters.base import LoadedModels, ModelAdapter, PromptEncoding

logger = logging.getLogger(__name__)


def precache_latents_and_embeddings(
    dataloader: Any,
    adapter: ModelAdapter,
    models: LoadedModels,
    accelerator: Any,
) -> tuple[list[Any], list[PromptEncoding]]:
    """Walk the dataloader once, encoding pixel_values → latents and prompts → embeds.

    The caches are returned as plain Python lists indexed by step
    number (NOT batch — DataLoader returns one batch per step, and
    we cache per-batch). The training loop then does
    ``latents = latents_cache[step].sample()`` to get a fresh
    sample from each batch's latent distribution.

    Note that ``vae.encode(...).latent_dist`` returns a Distribution
    object, not a tensor — caching the distribution lets the training
    loop sample noise differently on each pass. ``encode_prompt`` is
    deterministic, so we cache its output directly.

    Multi-rank behavior: this function runs **independently on every
    rank**, with each rank re-encoding the same data through its own
    copy of the VAE and text encoder. There is NO broadcast or shared
    cache — accelerate's DataLoader sharding under DDP would actually
    give each rank a disjoint subset of batches, but we run precache
    BEFORE ``accelerator.prepare`` to avoid that, so each rank sees
    the full dataset. The trade-off: ~30 GPU-seconds of duplicate
    encoding work per rank on a 4-GPU run, vs. the complexity of
    encoding once on rank 0 and broadcasting via
    ``accelerate.utils.broadcast_object_list`` (which doesn't handle
    Distribution objects natively and would need custom serialization).
    For our 45-image datasets the trade-off is fine; revisit if dataset
    sizes grow significantly.

    Cache memory cost rough order of magnitude for a 20-image dataset
    at 1024×1024:

    * Latents: 20 × (16 channels × 128 × 128 × 4 bytes float32) ≈ 20 MB
    * Embeddings: 20 × (512 tokens × 3072 hidden_dim × 4 bytes) ≈ 120 MB

    Both fit comfortably in CPU RAM. We don't move them back to GPU
    until they're indexed during the training step.
    """
    import torch
    from tqdm import tqdm

    if models.vae is None:
        raise RuntimeError(
            "precache_latents_and_embeddings called with a None VAE. "
            "Make sure the adapter populates models.vae before precaching."
        )
    if models.text_encoder is None:
        raise RuntimeError(
            "precache_latents_and_embeddings called with a None text_encoder. "
            "Make sure the adapter populates models.text_encoder before precaching."
        )

    latents_cache: list[Any] = []
    embeds_cache: list[PromptEncoding] = []

    show_progress = accelerator.is_local_main_process

    for batch in tqdm(
        dataloader,
        desc="Precaching latents + embeddings",
        disable=not show_progress,
    ):
        with torch.no_grad():
            pixel_values = batch["pixel_values"].to(
                accelerator.device,
                non_blocking=True,
                dtype=models.vae.dtype,
            )
            pixel_values = adapter.prepare_pixels(pixel_values)
            latent_dist = models.vae.encode(pixel_values).latent_dist
            latents_cache.append(latent_dist)

            prompt_encoding = adapter.encode_prompt(batch["prompts"], models)
            embeds_cache.append(prompt_encoding)

    logger.info(
        "Precached %d batches of latents + embeddings",
        len(latents_cache),
    )
    return latents_cache, embeds_cache


def free_models_after_precache(models: LoadedModels, keep_vae: bool = False) -> None:
    """Free VAE and text encoder from VRAM after precaching.

    If ``keep_vae`` is True, the VAE stays on device for sample image
    generation during training (~2GB VRAM cost). The text encoder is
    always freed since prompt encoding is cached.
    """
    if models.vae is not None and not keep_vae:
        models.vae = models.vae.to("cpu")
        models.vae = None
    if models.text_encoder is not None:
        models.text_encoder = models.text_encoder.to("cpu")
        models.text_encoder = None

    models.tokenizer = None

    from diffusers.training_utils import free_memory
    free_memory()

    freed = "text encoder" if keep_vae else "VAE + text encoder"
    logger.info("Freed %s after precaching", freed)
