# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""Flux.1 (dev, schnell) LoRA training adapter.

Flux.1 uses a flow-matching transformer with dual text encoders (CLIP + T5).
We train a transformer-only LoRA and leave both text encoders frozen — the
T5 would eat VRAM and extend training time for marginal quality gains on
character/style LoRAs.

Flux does not use transformer quantization: Flux.1-dev's transformer fits in
bf16 on A100-40GB alongside a rank-16 LoRA adapter and 8-bit Adam optimizer
state. If we later target smaller GPUs (L40S 24GB, g6e) we'll need a
BitsAndBytes quant path.

Model-specific forward step details:

* VAE latents are 4-D: [B, C, H, W]
* Latents are shifted/scaled by the VAE config before training
* Latents are packed into 1-D token sequences via ``FluxPipeline._pack_latents``
* Transformer call requires: hidden_states, timestep (/1000), guidance,
  pooled_projections, encoder_hidden_states, txt_ids, img_ids
* Output is unpacked via ``FluxPipeline._unpack_latents``

Prompt encoding uses the module-level ``encode_prompt`` function from the
vendored script's pattern, reimplemented here against the public API.

Heavy imports deferred to method bodies for py_compile compatibility.
"""

from __future__ import annotations

import logging
import re
from pathlib import Path
from typing import TYPE_CHECKING, Any, ClassVar

from .base import (
    AdapterInputs,
    LoadedModels,
    ModelAdapter,
    PromptEncoding,
    register_adapter,
    resolve_model_path,
)

if TYPE_CHECKING:
    import torch
    from accelerate import Accelerator

logger = logging.getLogger(__name__)

# Matches any "flux" followed by digits 2-9 (with optional separators), so
# Flux 2 / FLUX.2 / flux-2 / flux_2 / flux 2 / FLUX.9 are all excluded.
# Flux 1 variants (flux1, flux.1, flux-1, flux.1-dev, flux.1.1-dev) pass.
_FLUX_EXCLUDE_RE = re.compile(r"flux[\s._-]*[2-9]")


@register_adapter
class FluxAdapter(ModelAdapter):
    name: ClassVar[str] = "flux"
    description: ClassVar[str] = "Black Forest Labs FLUX.1 (dev, schnell) — flow-matching transformer"

    # Attention + feed-forward + dual-stream context projection layers.
    # Attention-only (like Qwen) under-fits Flux. Derived from the upstream
    # diffusers example at train_dreambooth_lora_flux.py:1267-1280.
    target_modules: ClassVar[list[str]] = [
        "attn.to_k",
        "attn.to_q",
        "attn.to_v",
        "attn.to_out.0",
        "attn.add_k_proj",
        "attn.add_q_proj",
        "attn.add_v_proj",
        "attn.to_add_out",
        "ff.net.0.proj",
        "ff.net.2",
        "ff_context.net.0.proj",
        "ff_context.net.2",
    ]

    # Per-model state set during load_models, read by encode_prompt/forward_step.
    _tokenizer_one: Any = None
    _tokenizer_two: Any = None
    _text_encoder_two: Any = None  # T5, kept as a second reference alongside models.text_encoder (CLIP)
    _vae_config_shift_factor: float = 0.0
    _vae_config_scaling_factor: float = 1.0
    _vae_config_block_out_channels: tuple = ()
    _guidance_scale: float = 3.5

    @classmethod
    def matches(cls, base_model: str) -> bool:
        s = base_model.lower()
        if _FLUX_EXCLUDE_RE.search(s):
            return False
        return "flux" in s

    def variant(self, base_model: str) -> str:
        s = base_model.lower()
        if "schnell" in s:
            return "schnell"
        if "dev" in s:
            return "dev"
        return "unknown"

    def load_models(
        self,
        inputs: AdapterInputs,
        accelerator: Accelerator,
    ) -> LoadedModels:
        import torch
        from diffusers import AutoencoderKL, FlowMatchEulerDiscreteScheduler, FluxTransformer2DModel
        from transformers import CLIPTokenizer, T5TokenizerFast

        model_path = resolve_model_path(inputs.base_model)

        weight_dtype = torch.float32
        if inputs.mixed_precision == "fp16":
            weight_dtype = torch.float16
        elif inputs.mixed_precision == "bf16":
            weight_dtype = torch.bfloat16

        # Tokenizers
        self._tokenizer_one = CLIPTokenizer.from_pretrained(
            model_path, subfolder="tokenizer",
        )
        self._tokenizer_two = T5TokenizerFast.from_pretrained(
            model_path, subfolder="tokenizer_2",
        )

        # Text encoders — loaded via import_model_class_from_model_name_or_path
        # pattern from the vendored script, but simplified: we know Flux uses
        # CLIPTextModel + T5EncoderModel.
        from transformers import CLIPTextModel, T5EncoderModel

        text_encoder_one = CLIPTextModel.from_pretrained(
            model_path, subfolder="text_encoder",
        )
        self._text_encoder_two = T5EncoderModel.from_pretrained(
            model_path, subfolder="text_encoder_2",
        )

        # Scheduler, VAE, transformer
        noise_scheduler = FlowMatchEulerDiscreteScheduler.from_pretrained(
            model_path, subfolder="scheduler",
        )
        vae = AutoencoderKL.from_pretrained(
            model_path, subfolder="vae",
        )
        transformer = FluxTransformer2DModel.from_pretrained(
            model_path, subfolder="transformer",
        )

        # Cache VAE config values needed in forward_step
        self._vae_config_shift_factor = vae.config.shift_factor
        self._vae_config_scaling_factor = vae.config.scaling_factor
        self._vae_config_block_out_channels = vae.config.block_out_channels

        # Move to device + cast to weight_dtype
        vae.to(accelerator.device, dtype=weight_dtype)
        transformer.to(accelerator.device, dtype=weight_dtype)
        text_encoder_one.to(accelerator.device, dtype=weight_dtype)
        self._text_encoder_two.to(accelerator.device, dtype=weight_dtype)

        logger.info(
            "Flux models loaded: transformer=%s, vae=%s, text_encoders=CLIP+T5",
            model_path, model_path,
        )

        return LoadedModels(
            transformer=transformer,
            vae=vae,
            text_encoder=text_encoder_one,  # CLIP — will be freed after precache
            tokenizer=self._tokenizer_one,
            scheduler=noise_scheduler,
        )

    def normalize_latents(self, latents: torch.Tensor) -> torch.Tensor:
        """Apply VAE shift/scale normalization for Flux."""
        return (latents - self._vae_config_shift_factor) * self._vae_config_scaling_factor

    def cleanup_after_precache(self) -> None:
        """Free the T5 text encoder held on the adapter."""
        if self._text_encoder_two is not None:
            self._text_encoder_two = self._text_encoder_two.to("cpu")
            self._text_encoder_two = None

        from diffusers.training_utils import free_memory
        free_memory()
        logger.info("Freed Flux T5 text encoder after precaching")

    def encode_prompt(
        self,
        prompts: list[str],
        models: LoadedModels,
    ) -> PromptEncoding:
        """Encode prompts through dual CLIP + T5 text encoders.

        Returns PromptEncoding with:
        - embeds: T5 hidden states [B, seq_len, hidden_dim]
        - pooled_embeds: CLIP pooled output [B, hidden_dim]
        - extras["text_ids"]: positional IDs for the transformer [seq_len, 3]
        """
        import torch

        device = models.text_encoder.device
        dtype = models.text_encoder.dtype
        max_sequence_length = 512

        # CLIP encoding → pooled_prompt_embeds
        text_inputs_one = self._tokenizer_one(
            prompts,
            padding="max_length",
            max_length=self._tokenizer_one.model_max_length,
            truncation=True,
            return_tensors="pt",
        )
        pooled_prompt_embeds = models.text_encoder(
            text_inputs_one.input_ids.to(device),
            output_hidden_states=False,
        ).pooler_output.to(dtype=dtype)

        # T5 encoding → prompt_embeds
        text_inputs_two = self._tokenizer_two(
            prompts,
            padding="max_length",
            max_length=max_sequence_length,
            truncation=True,
            return_tensors="pt",
        )
        prompt_embeds = self._text_encoder_two(
            text_inputs_two.input_ids.to(device),
        )[0].to(dtype=dtype)

        # text_ids: zeros tensor matching the T5 sequence length
        text_ids = torch.zeros(prompt_embeds.shape[1], 3).to(
            device=device, dtype=dtype,
        )

        return PromptEncoding(
            embeds=prompt_embeds,
            pooled_embeds=pooled_prompt_embeds,
            extras={"text_ids": text_ids},
        )

    def forward_step(
        self,
        transformer: Any,
        noisy_latents: torch.Tensor,
        timesteps: torch.Tensor,
        prompt_encoding: PromptEncoding,
        latent_shape: tuple[int, ...],
    ) -> torch.Tensor:
        """Flux forward: pack latents, run transformer, unpack.

        Latents are already normalized by normalize_latents before noise
        was added, so we work directly with noisy_latents here.
        """
        import torch
        from diffusers import FluxPipeline

        vae_scale_factor = 2 ** (len(self._vae_config_block_out_channels) - 1)

        # Prepare latent image IDs for positional encoding
        latent_image_ids = FluxPipeline._prepare_latent_image_ids(
            noisy_latents.shape[0],
            noisy_latents.shape[2] // 2,
            noisy_latents.shape[3] // 2,
            noisy_latents.device,
            noisy_latents.dtype,
        )

        # Pack latents into 1-D token sequence
        packed_noisy_model_input = FluxPipeline._pack_latents(
            noisy_latents,
            batch_size=noisy_latents.shape[0],
            num_channels_latents=noisy_latents.shape[1],
            height=noisy_latents.shape[2],
            width=noisy_latents.shape[3],
        )

        # Handle guidance embedding
        from diffusers.utils.torch_utils import is_compiled_module

        unwrapped = transformer
        # Unwrap to check config — handles DDP + compile wrappers
        if hasattr(transformer, "module"):
            unwrapped = transformer.module
        if is_compiled_module(unwrapped):
            unwrapped = unwrapped._orig_mod

        if unwrapped.config.guidance_embeds:
            guidance = torch.tensor([self._guidance_scale], device=noisy_latents.device)
            guidance = guidance.expand(noisy_latents.shape[0])
        else:
            guidance = None

        # Transformer forward
        model_pred = transformer(
            hidden_states=packed_noisy_model_input,
            timestep=timesteps / 1000,
            guidance=guidance,
            pooled_projections=prompt_encoding.pooled_embeds,
            encoder_hidden_states=prompt_encoding.embeds,
            txt_ids=prompt_encoding.extras["text_ids"],
            img_ids=latent_image_ids,
            return_dict=False,
        )[0]

        # Unpack back to spatial dimensions
        model_pred = FluxPipeline._unpack_latents(
            model_pred,
            height=latent_shape[2] * vae_scale_factor,
            width=latent_shape[3] * vae_scale_factor,
            vae_scale_factor=vae_scale_factor,
        )

        return model_pred

    def compute_target(
        self,
        noise: torch.Tensor,
        latents: torch.Tensor,
    ) -> torch.Tensor:
        """Flow-matching target: noise - model_input (latents already normalized)."""
        return noise - latents

    def generate_samples(
        self,
        transformer: Any,
        prompts: list[str],
        output_dir: Any,
        step: int,
        seed: int = 42,
        num_inference_steps: int = 20,
    ) -> list[Any]:
        """Generate sample images using the current LoRA weights."""
        import torch
        from diffusers import FluxPipeline
        from pathlib import Path

        output_dir = Path(output_dir)
        logger.info("Generating %d sample images at step %d", len(prompts), step)

        pipe = FluxPipeline.from_pretrained(
            resolve_model_path("black-forest-labs/FLUX.1-dev"),
            transformer=transformer,
            torch_dtype=torch.bfloat16,
        )
        pipe.to(transformer.device)

        sample_paths = []
        generator = torch.Generator(device=transformer.device).manual_seed(seed)

        with torch.inference_mode():
            for i, prompt in enumerate(prompts):
                prompt_dir = output_dir / "samples" / f"prompt-{i}"
                prompt_dir.mkdir(parents=True, exist_ok=True)
                sample_path = prompt_dir / f"step_{step:06d}.png"

                try:
                    image = pipe(
                        prompt=prompt,
                        num_inference_steps=num_inference_steps,
                        generator=generator,
                        guidance_scale=self._guidance_scale,
                        height=1024,
                        width=1024,
                    ).images[0]
                    image.save(sample_path)
                    sample_paths.append(sample_path)
                    logger.info("Saved sample: %s", sample_path)
                except Exception:
                    logger.warning("Failed to generate sample for prompt %d", i, exc_info=True)

        del pipe
        from diffusers.training_utils import free_memory
        free_memory()

        return sample_paths

    def save_lora(
        self,
        transformer: Any,
        output_dir: Path,
    ) -> Path:
        from diffusers import FluxPipeline
        from peft import get_peft_model_state_dict

        transformer_lora_layers = get_peft_model_state_dict(transformer)
        FluxPipeline.save_lora_weights(
            save_directory=str(output_dir),
            transformer_lora_layers=transformer_lora_layers,
        )
        return output_dir / "pytorch_lora_weights.safetensors"
