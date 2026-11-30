# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""ModelAdapter ABC + registry + shared dataclasses.

The contract between the shared training loop in ``loop.py`` and the
per-model-family code in ``flux.py``, ``qwen_image.py``, etc.

Each adapter subclass owns the model-specific bits:

* Which base_model strings it handles (``matches``)
* Variant detection (``variant``)
* Loading the transformer, VAE, text encoder, tokenizer, scheduler
  (``load_models``)
* Encoding a single prompt to embeddings, with per-model output shape
  (``encode_prompt``)
* Running the transformer forward and unpacking the prediction
  (``forward_step``)
* Computing the flow-matching target (``compute_target``)
* Saving the trained LoRA weights to disk via the model's pipeline
  (``save_lora``)

The training loop never imports a specific adapter — it calls these
methods through the ABC. Per-model state (e.g. Qwen's ``latents_mean``,
Flux's dual text encoders) is stored as instance attributes on the
adapter itself, set during ``load_models``.

Heavy imports (``torch``, ``diffusers``, ``accelerate``, ``peft``) are
deferred to the implementations — this module only imports stdlib +
``dataclasses`` + ``typing`` so it can be statically checked without
the ML stack installed.
"""

from __future__ import annotations

from abc import ABC, abstractmethod
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any, ClassVar

if TYPE_CHECKING:
    # Imported only for type hints; not evaluated at runtime so this
    # module can be imported without torch/accelerate installed.
    import torch
    from accelerate import Accelerator


# ---------- exceptions ----------


class UnsupportedModelError(Exception):
    """Raised when no registered adapter matches a base_model string."""


# ---------- input/output dataclasses ----------


@dataclass(frozen=True)
class AdapterInputs:
    """The subset of ``TrainingConfig`` an adapter needs.

    The orchestrator → adapter contract. Deliberately does not contain
    S3 / MLflow / Argo / cluster state — adapters train models, they
    don't deal with orchestration concerns.
    """

    base_model: str
    dataset_dir: Path
    output_dir: Path
    trigger_word: str
    output_name: str
    steps: int
    lr: float
    lora_rank: int
    resolution: int
    num_gpus: int
    resume_checkpoint: Path | None
    mixed_precision: str  # "bf16" or "fp16"
    bnb_quantization_config_path: Path | None  # only used by adapters that need it
    gradient_checkpointing: bool
    gradient_accumulation_steps: int
    checkpointing_steps: int
    sample_prompts: list[str] = field(default_factory=list)
    sample_interval: int = 0  # 0 = disabled


@dataclass
class LoadedModels:
    """The set of models an adapter loads from a base_model checkpoint.

    Mutable so the loop can update references during training (e.g. to
    swap in a compiled transformer) without forcing every adapter to
    rebuild the dataclass.

    Per-model extras (Qwen's ``latents_mean``, Flux's pooled text
    encoder, etc.) are stored as instance attributes on the adapter
    itself, NOT in this dataclass — keeps the loop's contract clean.
    """

    transformer: Any  # torch.nn.Module — the trainable transformer
    vae: Any | None  # may be None after precaching frees it
    text_encoder: Any | None  # may be None after precaching frees it
    tokenizer: Any | None  # may be None after precaching frees it
    scheduler: Any  # FlowMatchEulerDiscreteScheduler or equivalent


@dataclass
class PromptEncoding:
    """The output of ``ModelAdapter.encode_prompt``.

    Different model families return different combinations of tensors:

    * Qwen-Image: ``embeds`` + ``mask`` (single text encoder)
    * Flux: ``embeds`` + ``pooled_embeds`` (CLIP + T5)
    * SD 1.x / 2.x: ``embeds`` only

    Adapters fill the fields they use and leave the others as ``None``.
    The training loop passes the entire ``PromptEncoding`` back into
    ``forward_step``, where the adapter unpacks the fields it needs.
    """

    embeds: Any  # torch.Tensor
    mask: Any | None = None  # torch.Tensor — Qwen attention mask
    pooled_embeds: Any | None = None  # torch.Tensor — Flux CLIP pooled output
    extras: dict[str, Any] = field(default_factory=dict)  # escape hatch


# ---------- ABC ----------


class ModelAdapter(ABC):
    """A LoRA-trainable diffusion model family.

    Subclasses self-register via ``@register_adapter``; see
    ``adapters/__init__.py`` for the registration order.

    Adapters are stateful — ``load_models`` populates instance attributes
    (e.g. ``self._latents_mean``) that subsequent methods read. Each
    training run creates a fresh adapter instance via
    ``resolve_adapter(base_model)``, so cross-run state doesn't leak.
    """

    name: ClassVar[str]
    description: ClassVar[str]

    # PEFT LoraConfig.target_modules for this model family. Subclasses MUST
    # override this — the values differ significantly between architectures
    # and an attention-only target set will under-fit transformer-with-FFN
    # models like Flux. The shared training loop reads this attribute when
    # injecting the LoRA adapter; see trainer/loop.py::_inject_lora.
    #
    # Example values:
    #   Qwen-Image (attention only):
    #     ["to_k", "to_q", "to_v", "to_out.0"]
    #   Flux 1.x (attention + feed-forward + dual-stream):
    #     ["attn.to_k", "attn.to_q", "attn.to_v", "attn.to_out.0",
    #      "attn.add_k_proj", "attn.add_q_proj", "attn.add_v_proj", "attn.to_add_out",
    #      "ff.net.0.proj", "ff.net.2",
    #      "ff_context.net.0.proj", "ff_context.net.2"]
    #
    # See diffusers/examples/dreambooth/train_dreambooth_lora_flux.py:1257-1270
    # for the upstream Flux target list this is derived from.
    target_modules: ClassVar[list[str]]

    @classmethod
    @abstractmethod
    def matches(cls, base_model: str) -> bool:
        """Return True if this adapter handles ``base_model``.

        Implementations should tolerate both HF hub names
        (``Qwen/Qwen-Image``) and EFS-resident paths
        (``/models/checkpoints/qwen-image-2512``).
        """

    @abstractmethod
    def variant(self, base_model: str) -> str:
        """Return a subvariant tag (e.g. ``"dev"``, ``"2512"``, ``"base"``).

        Used for logging and variant-gated configuration choices.
        """

    @abstractmethod
    def load_models(
        self,
        inputs: AdapterInputs,
        accelerator: Accelerator,
    ) -> LoadedModels:
        """Load the model family's transformer, VAE, text encoder, etc.

        Called once on rank 0 (and once per non-rank-0 process under
        DDP). Should NOT call ``accelerator.prepare`` — the loop does
        that after LoRA injection.

        Adapters store any per-model state (e.g. ``latents_mean`` for
        Qwen, secondary text encoders for Flux) as instance attributes
        on ``self``. Subsequent methods access these via ``self.<name>``.

        Returns a ``LoadedModels`` dataclass. The training loop owns
        the lifecycle from here — it will inject LoRA, optionally call
        ``torch.compile``, and pass the model through ``accelerator.prepare``.
        """

    @abstractmethod
    def encode_prompt(
        self,
        prompts: list[str],
        models: LoadedModels,
    ) -> PromptEncoding:
        """Encode a batch of text prompts to embeddings.

        Called once per unique prompt during pre-caching (before the
        training loop) and never again — text encoder is freed before
        training starts. Returns a ``PromptEncoding`` whose fields
        depend on the model family.
        """

    @abstractmethod
    def forward_step(
        self,
        transformer: Any,
        noisy_latents: torch.Tensor,
        timesteps: torch.Tensor,
        prompt_encoding: PromptEncoding,
        latent_shape: tuple[int, ...],
    ) -> torch.Tensor:
        """Run the transformer forward pass and return the model prediction.

        Owns model-specific concerns:

        * Latent packing/unpacking (Qwen and Flux both pack latents into
          1-D sequences for the transformer; the unpack happens here)
        * Transformer call signature (kwargs differ per model family)
        * Any per-model preprocessing of prompt embeddings

        Returns the model prediction in the same shape as ``noisy_latents``,
        ready for the loss computation.
        """

    @abstractmethod
    def compute_target(
        self,
        noise: torch.Tensor,
        latents: torch.Tensor,
    ) -> torch.Tensor:
        """Compute the flow-matching target for a single training step.

        Default for most flow-matching models is ``noise - latents``,
        but kept as an override point in case a future model uses a
        different objective (e.g. v-prediction, x0-prediction, score
        matching).
        """

    def prepare_pixels(self, pixel_values: torch.Tensor) -> torch.Tensor:
        """Preprocess pixel values before VAE encoding during precaching.

        Override this to add model-specific dimensions (e.g. Qwen-Image's
        temporal dim). Default returns pixel values unchanged.
        """
        return pixel_values

    def normalize_latents(self, latents: torch.Tensor) -> torch.Tensor:
        """Normalize raw VAE latents for the flow-matching forward process.

        Called by the training loop BEFORE adding noise. Models like Flux
        apply shift/scale normalization; Qwen applies per-channel mean/std.
        The default implementation returns latents unchanged.
        """
        return latents

    def cleanup_after_precache(self) -> None:
        """Free adapter-held model references after precaching.

        Called by the training loop after ``free_models_after_precache``
        has freed the VAE and text encoder from ``LoadedModels``. Override
        this to release any adapter-specific model references (e.g. Flux's
        T5 text encoder, Qwen's text encoding pipeline) that hold VRAM.

        Default implementation is a no-op.
        """

    def generate_samples(
        self,
        transformer: Any,
        prompts: list[str],
        output_dir: Any,  # Path
        step: int,
        seed: int = 42,
        num_inference_steps: int = 20,
    ) -> list[Any]:
        """Generate sample images during training for visual progress tracking.

        Called every ``sample_interval`` steps on rank 0 with the unwrapped
        transformer (DDP + torch.compile stripped). The adapter builds an
        inference pipeline from its cached models (VAE, scheduler, text
        encoder) and runs denoising to produce images.

        Saves images to ``{output_dir}/samples/prompt-{i}/step_{N:06d}.png``
        and returns a list of paths for MLflow artifact logging.

        Default implementation returns empty (no samples). Override in
        adapters that support inference.
        """
        return []

    @abstractmethod
    def save_lora(
        self,
        transformer: Any,
        output_dir: Path,
    ) -> Path:
        """Save the trained LoRA weights to ``output_dir``.

        Each model family has its own ``Pipeline.save_lora_weights()``
        static method to call. Returns the path to the final
        ``.safetensors`` file (typically
        ``{output_dir}/pytorch_lora_weights.safetensors``).

        Called once on rank 0 after training succeeds.
        """


# ---------- registry ----------


_ADAPTERS: list[type[ModelAdapter]] = []


def register_adapter(cls: type[ModelAdapter]) -> type[ModelAdapter]:
    """Decorator: add a ModelAdapter subclass to the resolution registry."""
    _ADAPTERS.append(cls)
    return cls


def resolve_adapter(base_model: str) -> ModelAdapter:
    """Find the adapter that handles ``base_model``.

    Raises ``UnsupportedModelError`` with a list of registered adapters
    if no matcher returns True. The first adapter whose ``matches()``
    returns True wins; register more-specific adapters before more-general
    ones in ``adapters/__init__.py``.
    """
    for cls in _ADAPTERS:
        if cls.matches(base_model):
            return cls()
    supported = ", ".join(c.name for c in _ADAPTERS) or "(none)"
    raise UnsupportedModelError(
        f"No adapter matches base_model={base_model!r}. "
        f"Registered adapters: {supported}"
    )


# ---------- shared helpers (paths, defaults) ----------


EFS_MODEL_ROOT = Path("/models/checkpoints")


def resolve_model_path(base_model: str) -> str:
    """Return an EFS path if the model is pre-downloaded, else the HF hub name.

    The platform's model-downloader stages popular models under
    ``/models/checkpoints/{base_model}``. Adapters call this from their
    ``load_models`` implementations to avoid re-downloading multi-GB
    base models on every run.
    """
    candidates = [
        EFS_MODEL_ROOT / base_model,
        EFS_MODEL_ROOT / base_model.replace("/", "__"),
    ]
    for candidate in candidates:
        if candidate.is_dir():
            return str(candidate)
    return base_model
