# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""LoRA checkpoint save/load for the library-use trainer.

Wraps ``accelerator.save_state`` / ``load_state`` for mid-training
checkpoints and delegates to the adapter's ``save_lora`` for the
final ``pytorch_lora_weights.safetensors`` artifact.

The vendored Qwen and Flux scripts use ``register_save_state_pre_hook``
to write the LoRA weights in a ``Pipeline.save_lora_weights()``-compatible
format on every accelerate state save. We don't bother with the hook —
on every checkpoint, we save the accelerator state via the standard
API (which gives us resume capability) AND we save the LoRA weights
via the adapter's ``save_lora`` (which gives us a usable artifact at
every checkpoint, not just at the end). Slightly redundant but much
simpler than the hook system. ~5 MB of disk overhead per checkpoint.

Module-level imports kept stdlib-only; ``accelerate`` is imported
lazily inside the functions that need it.
"""

from __future__ import annotations

import logging
import os
import shutil
from pathlib import Path
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from accelerate import Accelerator

    from .adapters.base import ModelAdapter

logger = logging.getLogger(__name__)

CHECKPOINT_PREFIX = "checkpoint-"


def fully_unwrap_model(accelerator: Accelerator, model: Any) -> Any:
    """Unwrap both the DDP wrapper AND the torch.compile wrapper.

    ``accelerator.unwrap_model`` removes the ``DistributedDataParallel``
    wrapper but leaves the ``torch.compile``-introduced wrapper in place.
    For ``Pipeline.save_lora_weights`` calls, we need the underlying
    unwrapped module — saving from a compiled module produces
    incorrectly-keyed ``.safetensors`` because the compile wrapper
    rewrites parameter names.

    See ``diffusers/utils/torch_utils.py::is_compiled_module`` and the
    pattern at ``diffusers/examples/dreambooth/train_dreambooth_lora_flux.py:1291-1294``.
    """
    from diffusers.utils.torch_utils import is_compiled_module

    unwrapped = accelerator.unwrap_model(model)
    if is_compiled_module(unwrapped):
        unwrapped = unwrapped._orig_mod
    return unwrapped


def save_training_checkpoint(
    accelerator: Accelerator,
    adapter: ModelAdapter,
    transformer: Any,
    output_dir: Path,
    global_step: int,
    checkpoints_total_limit: int | None = None,
) -> Path:
    """Save accelerator state + LoRA weights at the current step.

    Creates ``{output_dir}/checkpoint-{global_step}/`` containing:

    * Accelerator state (model, optimizer, scheduler, RNG) for resume
    * ``pytorch_lora_weights.safetensors`` from the adapter's
      ``save_lora`` (usable as a standalone LoRA artifact)

    If ``checkpoints_total_limit`` is set, prunes the oldest
    checkpoints first so we never exceed the limit.

    Returns the path to the new checkpoint directory.
    """
    if checkpoints_total_limit is not None:
        _prune_old_checkpoints(output_dir, checkpoints_total_limit)

    save_path = output_dir / f"{CHECKPOINT_PREFIX}{global_step}"
    save_path.mkdir(parents=True, exist_ok=True)

    accelerator.save_state(str(save_path))
    logger.info("Saved accelerator state to %s", save_path)

    # Also save the LoRA weights in pipeline-loadable format. This makes
    # every checkpoint independently usable, not just the final one.
    # `fully_unwrap_model` strips both DDP and torch.compile wrappers —
    # saving directly from a compiled module produces mis-keyed safetensors.
    unwrapped = fully_unwrap_model(accelerator, transformer)
    adapter.save_lora(unwrapped, save_path)

    return save_path


def find_latest_local_checkpoint(output_dir: Path) -> Path | None:
    """Return the newest ``checkpoint-N`` directory under ``output_dir``.

    Used by ``orchestrator.py`` for non-rank-0 resume (rank 0
    downloads the checkpoint from S3, non-rank-0 picks it up from the
    shared container filesystem).
    """
    if not output_dir.exists():
        return None
    candidates = [
        p for p in output_dir.iterdir()
        if p.is_dir() and p.name.startswith(CHECKPOINT_PREFIX)
    ]
    if not candidates:
        return None
    return max(candidates, key=lambda p: _checkpoint_step(p.name))


def resume_from_checkpoint(
    accelerator: Accelerator,
    checkpoint_path: Path,
) -> int:
    """Load accelerator state from a checkpoint dir and return the step number.

    Mirrors the resume block in the vendored script
    (qwen_image.py:1426-1452). Caller is responsible for skipping
    initial training steps to match.
    """
    accelerator.print(f"Resuming from checkpoint {checkpoint_path}")
    accelerator.load_state(str(checkpoint_path))
    return _checkpoint_step(checkpoint_path.name)


def _checkpoint_step(name: str) -> int:
    """Parse ``checkpoint-1234`` into ``1234``."""
    if not name.startswith(CHECKPOINT_PREFIX):
        return 0
    try:
        return int(name[len(CHECKPOINT_PREFIX):])
    except ValueError:
        return 0


def _prune_old_checkpoints(output_dir: Path, total_limit: int) -> None:
    """Delete oldest checkpoints if keeping the new one would exceed the limit.

    Mirrors the vendored script's checkpoint cleanup logic
    (qwen_image.py:1593-1611). Called from ``save_training_checkpoint``
    BEFORE creating the new directory, so the limit accounts for the
    pending save.
    """
    existing = sorted(
        (p for p in output_dir.iterdir() if p.is_dir() and p.name.startswith(CHECKPOINT_PREFIX)),
        key=lambda p: _checkpoint_step(p.name),
    )
    # Need to leave room for the new checkpoint we're about to create.
    if len(existing) >= total_limit:
        num_to_remove = len(existing) - total_limit + 1
        to_remove = existing[:num_to_remove]
        logger.info(
            "%d checkpoints exist (limit=%d), removing %d: %s",
            len(existing),
            total_limit,
            num_to_remove,
            ", ".join(p.name for p in to_remove),
        )
        for path in to_remove:
            shutil.rmtree(path)
