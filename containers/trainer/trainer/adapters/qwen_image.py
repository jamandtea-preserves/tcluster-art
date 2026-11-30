# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""Qwen-Image (base, 2512) LoRA training adapter.

Qwen-Image is a 20B flow-matching transformer that does not fit on
A100-40GB in bf16 without quantization. This adapter always sets up
BitsAndBytes NF4 weight quantization via the ``bnb_quantization_config_path``
field in ``AdapterInputs``.

NF4 is chosen over Quanto qfloat8 because:

1. NF4 uses ~6 GB less VRAM than qfloat8 for a 20B transformer, which
   creates headroom for activations and optimizer state.
2. The upstream diffusers example already has the BitsAndBytes code path
   wired and tested.

Model-specific forward step details:

* VAE latents are 5-D: [B, C, T, H, W] (temporal dim T=1 for images)
* Latents are normalized with per-channel mean/std from the VAE config
* Latents are permuted to [B, T, C, H, W] before packing into 1-D tokens
* Transformer call requires: hidden_states, encoder_hidden_states,
  encoder_hidden_states_mask, timestep (/1000), img_shapes
* Output is unpacked via ``QwenImagePipeline._unpack_latents``

Prompt encoding uses a QwenImagePipeline instance's ``encode_prompt``
method, which handles the Qwen2 tokenizer + text encoder.

Heavy imports deferred to method bodies for py_compile compatibility.
"""

from __future__ import annotations

import json
import logging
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

_NF4_CONFIG_FILENAME = "bnb_nf4_config.json"


@register_adapter
class QwenImageAdapter(ModelAdapter):
    name: ClassVar[str] = "qwen_image"
    description: ClassVar[str] = "Alibaba Qwen-Image (base, 2512) — flow-matching 20B transformer"

    # Attention-only targets. Qwen-Image's architecture doesn't benefit
    # from FF layer targeting the way Flux does.
    target_modules: ClassVar[list[str]] = [
        "to_k",
        "to_q",
        "to_v",
        "to_out.0",
    ]

    # Per-model state set during load_models, read by forward_step.
    _latents_mean: Any = None  # torch.Tensor [1, C, 1, 1, 1]
    _latents_std: Any = None   # torch.Tensor [1, C, 1, 1, 1] (already inverted: 1/std)
    _vae_scale_factor: int = 1
    _text_encoding_pipeline: Any = None
    _resolution: int = 1024

    @classmethod
    def matches(cls, base_model: str) -> bool:
        s = base_model.lower()
        return "qwen" in s and "image" in s

    def variant(self, base_model: str) -> str:
        if "2512" in base_model:
            return "2512"
        return "base"

    def load_models(
        self,
        inputs: AdapterInputs,
        accelerator: Accelerator,
    ) -> LoadedModels:
        import torch
        from diffusers import (
            AutoencoderKLQwenImage,
            FlowMatchEulerDiscreteScheduler,
            QwenImagePipeline,
            QwenImageTransformer2DModel,
        )
        from transformers import Qwen2Tokenizer, Qwen2_5_VLForConditionalGeneration  # gitleaks:allow (class names, not a secret)

        model_path = resolve_model_path(inputs.base_model)
        self._resolution = inputs.resolution

        weight_dtype = torch.float32
        if inputs.mixed_precision == "fp16":
            weight_dtype = torch.float16
        elif inputs.mixed_precision == "bf16":
            weight_dtype = torch.bfloat16

        # Tokenizer
        tokenizer = Qwen2Tokenizer.from_pretrained(
            model_path, subfolder="tokenizer",
        )

        # Scheduler with Qwen's shift=3.0
        noise_scheduler = FlowMatchEulerDiscreteScheduler.from_pretrained(
            model_path, subfolder="scheduler", shift=3.0,
        )

        # VAE
        vae = AutoencoderKLQwenImage.from_pretrained(
            model_path, subfolder="vae",
        )

        # Cache VAE-derived normalization constants
        self._vae_scale_factor = 2 ** len(vae.temperal_downsample)
        self._latents_mean = (
            torch.tensor(vae.config.latents_mean)
            .view(1, vae.config.z_dim, 1, 1, 1)
            .to(accelerator.device)
        )
        self._latents_std = (
            1.0 / torch.tensor(vae.config.latents_std)
            .view(1, vae.config.z_dim, 1, 1, 1)
            .to(accelerator.device)
        )

        # Text encoder
        text_encoder = Qwen2_5_VLForConditionalGeneration.from_pretrained(
            model_path, subfolder="text_encoder", torch_dtype=weight_dtype,
        )

        # Quantized transformer loading
        quantization_config = None
        if inputs.bnb_quantization_config_path is not None:
            with open(inputs.bnb_quantization_config_path) as f:
                config_kwargs = json.load(f)
                if "load_in_4bit" in config_kwargs and config_kwargs["load_in_4bit"]:
                    config_kwargs["bnb_4bit_compute_dtype"] = weight_dtype
            from diffusers import BitsAndBytesConfig
            quantization_config = BitsAndBytesConfig(**config_kwargs)

        transformer = QwenImageTransformer2DModel.from_pretrained(
            model_path,
            subfolder="transformer",
            quantization_config=quantization_config,
            torch_dtype=weight_dtype,
        )

        if quantization_config is not None:
            from peft import prepare_model_for_kbit_training
            transformer = prepare_model_for_kbit_training(
                transformer, use_gradient_checkpointing=False,
            )

        # Move to device
        vae.to(accelerator.device, dtype=weight_dtype)
        text_encoder.to(accelerator.device, dtype=weight_dtype)
        # Quantized transformer: only move device, not dtype (BnB manages dtype)
        if quantization_config is not None:
            transformer.to(device=accelerator.device)
        else:
            transformer.to(accelerator.device, dtype=weight_dtype)

        # Build text encoding pipeline for prompt encoding
        self._text_encoding_pipeline = QwenImagePipeline.from_pretrained(
            model_path,
            vae=None,
            transformer=None,
            tokenizer=tokenizer,
            text_encoder=text_encoder,
            scheduler=None,
        )

        logger.info(
            "Qwen-Image models loaded: transformer=%s (quantized=%s), vae=%s",
            model_path,
            quantization_config is not None,
            model_path,
        )

        return LoadedModels(
            transformer=transformer,
            vae=vae,
            text_encoder=text_encoder,
            tokenizer=tokenizer,
            scheduler=noise_scheduler,
        )

    def prepare_pixels(self, pixel_values: torch.Tensor) -> torch.Tensor:
        """Add temporal dimension for Qwen-Image VAE.

        AutoencoderKLQwenImage.encode() expects [B, C, T, H, W] but our
        dataset returns [B, C, H, W]. Unsqueeze dim=2 to add T=1.
        """
        return pixel_values.unsqueeze(2)

    def normalize_latents(self, latents: torch.Tensor) -> torch.Tensor:
        """Apply per-channel mean/std normalization for Qwen-Image."""
        return (latents - self._latents_mean) * self._latents_std

    def cleanup_after_precache(self) -> None:
        """Free the text encoding pipeline held on the adapter."""
        if self._text_encoding_pipeline is not None:
            self._text_encoding_pipeline = self._text_encoding_pipeline.to("cpu")
            self._text_encoding_pipeline = None

        from diffusers.training_utils import free_memory
        free_memory()
        logger.info("Freed Qwen text encoding pipeline after precaching")

    def encode_prompt(
        self,
        prompts: list[str],
        models: LoadedModels,
    ) -> PromptEncoding:
        """Encode prompts through Qwen2 text encoder.

        Returns PromptEncoding with:
        - embeds: text hidden states [B, seq_len, hidden_dim]
        - mask: attention mask [B, seq_len]
        """
        import torch

        with torch.no_grad():
            prompt_embeds, prompt_embeds_mask = self._text_encoding_pipeline.encode_prompt(
                prompt=prompts, max_sequence_length=512,
            )

        return PromptEncoding(
            embeds=prompt_embeds,
            mask=prompt_embeds_mask,
        )

    def forward_step(
        self,
        transformer: Any,
        noisy_latents: torch.Tensor,
        timesteps: torch.Tensor,
        prompt_encoding: PromptEncoding,
        latent_shape: tuple[int, ...],
    ) -> torch.Tensor:
        """Qwen-Image forward: permute, pack, run transformer, unpack.

        Latents are already normalized by normalize_latents before noise
        was added, so we work directly with noisy_latents here.
        """
        from diffusers import QwenImagePipeline

        bsz = noisy_latents.shape[0]

        # img_shapes for the transformer
        img_shapes = [
            (1, self._resolution // self._vae_scale_factor // 2,
             self._resolution // self._vae_scale_factor // 2)
        ] * bsz

        # Permute from [B, C, T, H, W] to [B, T, C, H, W] then pack
        noisy_model_input = noisy_latents.permute(0, 2, 1, 3, 4)
        packed_noisy_model_input = QwenImagePipeline._pack_latents(
            noisy_model_input,
            batch_size=noisy_latents.shape[0],
            num_channels_latents=noisy_latents.shape[1],
            height=noisy_latents.shape[3],
            width=noisy_latents.shape[4],
        )

        # Transformer forward
        model_pred = transformer(
            hidden_states=packed_noisy_model_input,
            encoder_hidden_states=prompt_encoding.embeds,
            encoder_hidden_states_mask=prompt_encoding.mask,
            timestep=timesteps / 1000,
            img_shapes=img_shapes,
            return_dict=False,
        )[0]

        # Unpack back to spatial dimensions
        model_pred = QwenImagePipeline._unpack_latents(
            model_pred, self._resolution, self._resolution, self._vae_scale_factor,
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
        from diffusers import QwenImagePipeline
        from pathlib import Path

        output_dir = Path(output_dir)
        logger.info("Generating %d sample images at step %d", len(prompts), step)

        # Build pipeline from cached components + training transformer
        pipe = QwenImagePipeline.from_pretrained(
            resolve_model_path(self._resolution and "Qwen/Qwen-Image-2512" or "Qwen/Qwen-Image"),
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
                        height=self._resolution,
                        width=self._resolution,
                    ).images[0]
                    image.save(sample_path)
                    sample_paths.append(sample_path)
                    logger.info("Saved sample: %s", sample_path)
                except Exception:
                    logger.warning("Failed to generate sample for prompt %d", i, exc_info=True)

        # Clean up pipeline to reclaim VRAM
        del pipe
        from diffusers.training_utils import free_memory
        free_memory()

        return sample_paths

    def save_lora(
        self,
        transformer: Any,
        output_dir: Path,
    ) -> Path:
        from diffusers import QwenImagePipeline
        from peft import get_peft_model_state_dict

        transformer_lora_layers = get_peft_model_state_dict(transformer)
        QwenImagePipeline.save_lora_weights(
            save_directory=str(output_dir),
            transformer_lora_layers=transformer_lora_layers,
        )
        return output_dir / "pytorch_lora_weights.safetensors"


def write_nf4_config_json(output_dir: Path) -> Path:
    """Write the BitsAndBytes NF4 config JSON and return its path.

    Called by the orchestrator before constructing AdapterInputs.
    NF4 with double quantization + bfloat16 compute dtype is the standard
    Qwen-Image recipe from the upstream diffusers example README.
    """
    output_dir.mkdir(parents=True, exist_ok=True)
    path = output_dir / _NF4_CONFIG_FILENAME
    path.write_text(
        json.dumps(
            {
                "load_in_4bit": True,
                "bnb_4bit_quant_type": "nf4",
                "bnb_4bit_use_double_quant": True,
                "bnb_4bit_compute_dtype": "bfloat16",
            }
        )
    )
    return path
