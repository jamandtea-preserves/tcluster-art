# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""Flow-matching loss + sigma sampling helpers.

Ports the core flow-matching training math from the vendored Qwen and
Flux scripts into our own code, so the training loop in ``loop.py``
can stay model-agnostic. All four utilities here are shared between
Flux and Qwen and any future flow-matching model family.

Why not just call diffusers' own utilities directly:

* ``diffusers.training_utils.compute_density_for_timestep_sampling``
  IS imported and used here — that one is a stable library function,
  not an example-script helper, so it's safe to depend on.
* ``diffusers.training_utils.compute_loss_weighting_for_sd3`` likewise.
* The ``get_sigmas`` helper in the vendored scripts is a few lines of
  index lookup against the noise scheduler's sigma schedule. We
  reimplement it here so we don't have to import from the scheduler's
  private state.

Heavy imports (``torch``, ``diffusers``) are deferred to function
bodies so this module passes ``py_compile`` without the ML stack.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    import torch


def sample_flow_matching_timesteps(
    batch_size: int,
    noise_scheduler: Any,
    weighting_scheme: str = "none",
    logit_mean: float = 0.0,
    logit_std: float = 1.0,
    mode_scale: float = 1.29,
) -> tuple[torch.Tensor, torch.Tensor]:
    """Sample ``batch_size`` timesteps and corresponding sigmas.

    Uses ``diffusers.training_utils.compute_density_for_timestep_sampling``
    to support the same weighting schemes the vendored scripts do
    (``none``, ``logit_normal``, ``mode``, ``cosmap``, ``sigma_sqrt``).
    For the default ``"none"``, sampling is uniform across the
    scheduler's discrete timestep grid.

    Returns ``(timesteps, sigmas)`` both shaped ``(batch_size,)``.
    Caller is responsible for ``.to(device)``-ing them as needed.
    """
    import torch
    from diffusers.training_utils import compute_density_for_timestep_sampling

    u = compute_density_for_timestep_sampling(
        weighting_scheme=weighting_scheme,
        batch_size=batch_size,
        logit_mean=logit_mean,
        logit_std=logit_std,
        mode_scale=mode_scale,
    )
    indices = (u * noise_scheduler.config.num_train_timesteps).long()
    timesteps = noise_scheduler.timesteps[indices]
    sigmas = get_sigmas(timesteps, noise_scheduler)
    return timesteps, sigmas


def get_sigmas(
    timesteps: torch.Tensor,
    noise_scheduler: Any,
    n_dim: int = 5,
    dtype: Any = None,
) -> torch.Tensor:
    """Look up the per-timestep sigma values from a noise scheduler.

    Mirrors the ``get_sigmas`` helper inside the vendored Qwen and
    Flux training loops. Returns a tensor with the same number of
    dimensions as the latents (default ``n_dim=5`` for Qwen-Image
    which has 5-D latents; pass ``n_dim=4`` for Flux's 4-D latents).
    """
    import torch

    if dtype is None:
        dtype = torch.float32

    sigmas = noise_scheduler.sigmas.to(dtype=dtype, device=timesteps.device)
    schedule_timesteps = noise_scheduler.timesteps.to(timesteps.device)

    step_indices = [
        (schedule_timesteps == t).nonzero().item() for t in timesteps
    ]
    sigma = sigmas[step_indices].flatten()
    while len(sigma.shape) < n_dim:
        sigma = sigma.unsqueeze(-1)
    return sigma


def add_flow_matching_noise(
    latents: torch.Tensor,
    noise: torch.Tensor,
    sigmas: torch.Tensor,
) -> torch.Tensor:
    """Compute ``(1 - sigma) * latents + sigma * noise``.

    The flow-matching forward process. Equivalent to the line

        noisy_model_input = (1.0 - sigmas) * model_input + sigmas * noise

    in both vendored training scripts. Extracted so the training loop
    in ``loop.py`` doesn't have to inline the formula.
    """
    return (1.0 - sigmas) * latents + sigmas * noise


def compute_flow_matching_loss(
    model_pred: torch.Tensor,
    target: torch.Tensor,
    sigmas: torch.Tensor,
    weighting_scheme: str = "none",
) -> torch.Tensor:
    """Compute the weighted MSE loss for flow-matching training.

    Uses ``diffusers.training_utils.compute_loss_weighting_for_sd3``
    to support the same weighting schemes as
    ``sample_flow_matching_timesteps``. For ``"none"``, weighting is
    uniform (1.0) across all elements.

    Returns a scalar loss tensor ready for ``accelerator.backward()``.
    """
    import torch
    from diffusers.training_utils import compute_loss_weighting_for_sd3

    weighting = compute_loss_weighting_for_sd3(
        weighting_scheme=weighting_scheme, sigmas=sigmas
    )
    # Element-wise weighted squared error, mean across spatial dims, mean across batch.
    loss_per_sample = torch.mean(
        (weighting.float() * (model_pred.float() - target.float()) ** 2).reshape(
            target.shape[0], -1
        ),
        dim=1,
    )
    return loss_per_sample.mean()
