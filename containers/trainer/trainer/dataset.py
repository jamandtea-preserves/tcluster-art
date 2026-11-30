# Copyright 2026 Jam & Tea Studios, Inc.
# Portions derived from the Hugging Face diffusers example training scripts
# (https://github.com/huggingface/diffusers), Copyright The HuggingFace Team,
# licensed under the Apache License 2.0, and modified.
# SPDX-License-Identifier: Apache-2.0
"""Direct image + caption dataset.

Replaces the vendored ``DreamBoothDataset`` and the
``write_metadata_jsonl`` adapter that exists only to satisfy diffusers'
``load_dataset("imagefolder", ...)`` heuristic. We load images directly
via PIL and captions directly from ``.txt`` sidecars — no
``datasets`` library, no ``metadata.jsonl``, no auto-detection of
which loader to pick based on file types in the directory.

Run #4's failure mode (``ValueError: --image_column 'image' not found
in dataset columns. Dataset columns are: text``) is structurally
impossible here because we never go through ``load_dataset``.

The dataset returns dicts with ``pixel_values`` and ``prompt``, matching
the shape the precaching helper in ``precache.py`` expects. Single
resolution per training run (no aspect ratio bucketing) — that's a
deliberate scope decision; SimpleTuner has bucketing and we don't need
it for our use case.

The dataset class is intentionally simple — ~60 lines of focused code.
If we need bucketing or multi-resolution later, that's a separate
``BucketedImageFolderDataset`` class, not a feature flag on this one.
"""

from __future__ import annotations

import logging
from pathlib import Path
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    import torch

logger = logging.getLogger(__name__)

IMAGE_EXTENSIONS = frozenset({".png", ".jpg", ".jpeg", ".webp"})


class ImageFolderLoraDataset:
    """Loads (image_tensor, caption_string) pairs from a flat directory.

    Expected layout::

        {dataset_dir}/
            image1.jpg
            image1.txt   <- caption sidecar
            image2.png
            image2.txt
            ...

    Each image has a sibling ``.txt`` file with the same stem containing
    the caption. Images without a matching sidecar are skipped at
    construction time with a warning.

    The dataset returns dicts of the form::

        {
            "pixel_values": torch.Tensor,  # CHW float32 in [-1, 1]
            "prompt": str,
        }

    Image preprocessing: resize the shorter edge to ``resolution``,
    optionally center-crop to a square (configurable), normalize to
    ``[-1, 1]`` (the convention used by Stable Diffusion / Flux / Qwen
    VAEs). No random flipping by default — character LoRAs typically
    need preserved orientation.
    """

    def __init__(
        self,
        dataset_dir: Path,
        resolution: int,
        center_crop: bool = True,
        random_flip: bool = False,
    ) -> None:
        self.dataset_dir = Path(dataset_dir)
        self.resolution = resolution
        self.center_crop = center_crop
        self.random_flip = random_flip

        self._items: list[tuple[Path, str]] = self._scan()
        if not self._items:
            raise ValueError(
                f"No image+caption pairs found in {dataset_dir}. "
                "Expected images with matching .txt caption sidecars."
            )

        # Lazy-built transforms — torchvision is a heavy import and we
        # don't want module-level py_compile to require it.
        self._transforms: Any | None = None

        logger.info(
            "ImageFolderLoraDataset: %d image+caption pairs from %s",
            len(self._items), dataset_dir,
        )

    def _scan(self) -> list[tuple[Path, str]]:
        """Walk the directory and pair each image with its caption sidecar."""
        items: list[tuple[Path, str]] = []
        for entry in sorted(self.dataset_dir.iterdir()):
            if not entry.is_file():
                continue
            if entry.suffix.lower() not in IMAGE_EXTENSIONS:
                continue
            sidecar = entry.with_suffix(".txt")
            if not sidecar.exists():
                logger.warning(
                    "Skipping %s — no caption sidecar (.txt) found",
                    entry.name,
                )
                continue
            caption = sidecar.read_text(encoding="utf-8").strip()
            if not caption:
                logger.warning(
                    "Skipping %s — caption sidecar is empty",
                    entry.name,
                )
                continue
            items.append((entry, caption))
        return items

    def _build_transforms(self):
        """Build the torchvision transform pipeline. Lazy to defer imports."""
        from torchvision import transforms

        ops: list[Any] = [
            transforms.Resize(
                self.resolution,
                interpolation=transforms.InterpolationMode.BILINEAR,
            ),
        ]
        if self.center_crop:
            ops.append(transforms.CenterCrop(self.resolution))
        if self.random_flip:
            ops.append(transforms.RandomHorizontalFlip())
        ops.extend([
            transforms.ToTensor(),
            transforms.Normalize([0.5], [0.5]),  # [0,1] -> [-1,1]
        ])
        return transforms.Compose(ops)

    def __len__(self) -> int:
        return len(self._items)

    def __getitem__(self, index: int) -> dict[str, Any]:
        from PIL import Image

        if self._transforms is None:
            self._transforms = self._build_transforms()

        path, caption = self._items[index]
        image = Image.open(path).convert("RGB")
        pixel_values = self._transforms(image)
        return {"pixel_values": pixel_values, "prompt": caption}


def collate_fn(batch: list[dict[str, Any]]) -> dict[str, Any]:
    """Stack a list of dataset items into a batch dict.

    Used as the ``collate_fn`` for ``torch.utils.data.DataLoader``.
    Images are stacked into a single tensor; prompts are kept as a
    list of strings (the precaching helper encodes them in bulk).
    """
    import torch

    pixel_values = torch.stack([item["pixel_values"] for item in batch])
    prompts = [item["prompt"] for item in batch]
    return {"pixel_values": pixel_values, "prompts": prompts}
