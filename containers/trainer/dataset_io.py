# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""S3 <-> local filesystem helpers for training datasets and outputs.

Owns inbound dataset downloads, caption sidecar management, outbound
directory uploads, and locating the final safetensors + sample images
after training.

Does not own checkpoints (see checkpoints.py) or MLflow (see mlflow_run.py).
"""

from __future__ import annotations

import json
import logging
import os
from pathlib import Path
from urllib.parse import urlparse

logger = logging.getLogger(__name__)

IMAGE_EXTENSIONS = {".png", ".jpg", ".jpeg", ".webp"}
METADATA_FILENAME = "metadata.jsonl"
DIFFUSERS_LORA_FILENAME = "pytorch_lora_weights.safetensors"


def parse_s3_uri(uri: str) -> tuple[str, str]:
    """Parse an S3 URI into a (bucket, key_prefix) tuple."""
    parsed = urlparse(uri)
    if parsed.scheme != "s3":
        raise ValueError(f"Expected s3:// URI, got: {uri}")
    bucket = parsed.netloc
    key_prefix = parsed.path.lstrip("/")
    return bucket, key_prefix


def download_dataset(s3_client, bucket: str, prefix: str, local_dir: Path) -> int:
    """Download images and caption sidecars from S3 into a single flat directory.

    The platform stores images under ``{prefix}/images/`` and caption .txt
    sidecars under ``{prefix}/captions/``. The diffusers imagefolder loader
    wants both in the same directory matched by filename stem, so we flatten
    the two prefixes into ``local_dir`` here.

    Returns the number of image files downloaded.
    """
    local_dir.mkdir(parents=True, exist_ok=True)
    paginator = s3_client.get_paginator("list_objects_v2")
    image_count = 0

    for sub_prefix in ["images/", "captions/"]:
        full_prefix = prefix.rstrip("/") + "/" + sub_prefix
        for page in paginator.paginate(Bucket=bucket, Prefix=full_prefix):
            for obj in page.get("Contents", []):
                key = obj["Key"]
                filename = os.path.basename(key)
                if not filename:
                    continue
                # Defensive validation: reject filenames with path components.
                # `os.path.basename` already strips directory prefixes (so
                # `images/../etc/passwd` becomes `passwd`), but an explicit
                # check protects against future regressions and adversarial
                # S3 keys that the platform-service might not have validated.
                # The dataset bucket is currently sourced from our own
                # platform-service which validates uploads, so this is
                # belt-and-suspenders rather than a known threat.
                if "/" in filename or "\\" in filename or filename in (".", ".."):
                    logger.warning(
                        "Skipping S3 key with suspicious filename: bucket=%s key=%s",
                        bucket, key,
                    )
                    continue
                local_path = local_dir / filename
                logger.info("Downloading s3://%s/%s -> %s", bucket, key, local_path)
                s3_client.download_file(bucket, key, str(local_path))
                if sub_prefix == "images/":
                    image_count += 1

    logger.info("Downloaded dataset: %d images to %s", image_count, local_dir)
    return image_count


def write_metadata_jsonl(dataset_dir: Path, trigger_word: str) -> int:
    """Write a metadata.jsonl next to the images so diffusers can load it.

    Scans ``dataset_dir`` for image files and pairs each with a caption
    read from a matching ``{stem}.txt`` sidecar. Writes one JSONL row per
    image in the format the HuggingFace ``imagefolder`` loader expects:
    ``{"file_name": "...", "prompt": "..."}``.

    After writing each row, the corresponding ``.txt`` sidecar is
    **deleted from disk**. Reason: when the vendored training script (a
    diffusers example script, no longer in this repository)
    calls ``load_dataset(args.dataset_name)`` with our local dataset
    path, HuggingFace's ``datasets`` library walks the directory and
    auto-detects the loader based on file types. Leaving the ``.txt``
    sidecars in place causes ``datasets`` to pick the **text loader**
    (one row per ``.txt`` file with a single ``text`` column) instead
    of the imagefolder loader. The training script then crashes with
    ``ValueError: --image_column value 'image' not found in dataset
    columns. Dataset columns are: text``. Removing the sidecars after
    absorbing them into ``metadata.jsonl`` forces the right loader to
    be picked. This was Run #4's failure mode.

    Bare trigger-word fallback
    --------------------------
    If **zero** images in the dataset have a matching ``.txt`` sidecar,
    this function falls back to writing ``trigger_word`` as the prompt
    for every image. This is the standard pattern for style-LoRA training
    on uncaptioned datasets — the model learns to associate the style
    with the trigger word, without per-image content captions. It's how
    people train ``skip-caption=true`` datasets in ai-toolkit, OneTrainer,
    kohya, etc.

    The fallback only triggers when sidecars are **completely absent**.
    A partial-caption dataset (some images have sidecars, some don't)
    is treated as a user error: the labeled images are kept and the
    unlabeled ones are skipped with a warning. If this leaves zero
    rows, the caller (orchestrator) will fail-fast on the return value.

    Returns the number of rows written.

    Note: ``caption.py`` already prepends ``trigger_word`` to each caption
    before uploading to S3, so this function does NOT re-inject it into
    per-image sidecar captions. The ``trigger_word`` parameter is only
    used by the bare-fallback path.
    """
    images = [
        p for p in sorted(dataset_dir.iterdir())
        if p.is_file() and p.suffix.lower() in IMAGE_EXTENSIONS
    ]

    sidecar_count = sum(1 for img in images if img.with_suffix(".txt").exists())
    bare_fallback = sidecar_count == 0 and len(images) > 0
    if bare_fallback:
        logger.warning(
            "No caption sidecars found for any of %d images — falling back to "
            "bare trigger word %r as the prompt for every image. This is the "
            "standard pattern for style-LoRA training on uncaptioned datasets; "
            "if you intended per-image captions, re-run with auto-caption "
            "enabled or upload .txt sidecars alongside each image.",
            len(images), trigger_word,
        )

    metadata_path = dataset_dir / METADATA_FILENAME
    rows_written = 0
    skipped = 0
    with open(metadata_path, "w", encoding="utf-8") as fh:
        for image in images:
            sidecar = image.with_suffix(".txt")
            if bare_fallback:
                prompt = trigger_word
            elif not sidecar.exists():
                logger.warning("Skipping %s — no caption sidecar found", image.name)
                skipped += 1
                continue
            else:
                prompt = sidecar.read_text(encoding="utf-8").strip()
                # Delete the sidecar now that its content lives in metadata.jsonl.
                # See the function docstring for the load_dataset auto-detection
                # rationale — leaving sidecars in place breaks training.
                sidecar.unlink()
            fh.write(json.dumps({"file_name": image.name, "prompt": prompt}) + "\n")
            rows_written += 1

    suffix = " [bare trigger-word fallback]" if bare_fallback else ""
    logger.info(
        "Wrote %s: %d rows (%d images skipped)%s",
        metadata_path, rows_written, skipped, suffix,
    )
    return rows_written


def ensure_caption_sidecars(dataset_dir: Path, trigger_word: str) -> int:
    """Ensure every image in ``dataset_dir`` has a caption sidecar.

    The library-use trainer's ``ImageFolderLoraDataset`` reads captions
    directly from ``.txt`` sidecars (no ``metadata.jsonl`` needed). This
    function handles the bare-fallback case: when NO images have sidecars,
    it writes ``trigger_word`` as the caption for every image — the standard
    pattern for style-LoRA training on uncaptioned datasets.

    Returns the count of image+caption pairs ready for training.
    """
    images = [
        p for p in sorted(dataset_dir.iterdir())
        if p.is_file() and p.suffix.lower() in IMAGE_EXTENSIONS
    ]

    sidecar_count = sum(1 for img in images if img.with_suffix(".txt").exists())

    if sidecar_count == 0 and len(images) > 0:
        logger.warning(
            "No caption sidecars found for any of %d images — writing bare "
            "trigger word %r as caption for every image (style-LoRA fallback).",
            len(images), trigger_word,
        )
        for image in images:
            sidecar = image.with_suffix(".txt")
            sidecar.write_text(trigger_word, encoding="utf-8")
        return len(images)

    if sidecar_count < len(images):
        missing = len(images) - sidecar_count
        logger.warning(
            "%d of %d images lack caption sidecars — they will be skipped "
            "during training. Re-run with auto-caption enabled to caption "
            "all images.",
            missing, len(images),
        )

    return sidecar_count


def upload_directory_to_s3(s3_client, local_dir: Path, bucket: str, s3_prefix: str) -> int:
    """Upload every file under ``local_dir`` to S3 under ``s3_prefix`` recursively.

    Returns the number of files uploaded.
    """
    uploaded = 0
    for local_path in local_dir.rglob("*"):
        if not local_path.is_file():
            continue
        relative = local_path.relative_to(local_dir)
        s3_key = s3_prefix.rstrip("/") + "/" + str(relative)
        logger.info("Uploading %s -> s3://%s/%s", local_path, bucket, s3_key)
        s3_client.upload_file(str(local_path), bucket, s3_key)
        uploaded += 1
    return uploaded


def find_final_safetensors(output_dir: Path) -> Path | None:
    """Find the final LoRA safetensors file written by the diffusers trainer.

    Both ``FluxPipeline.save_lora_weights`` and
    ``QwenImagePipeline.save_lora_weights`` write to
    ``{output_dir}/pytorch_lora_weights.safetensors`` at the end of training.
    We check that canonical location first; the rglob fallback catches
    future scripts that might save elsewhere.
    """
    canonical = output_dir / DIFFUSERS_LORA_FILENAME
    if canonical.exists():
        return canonical

    candidates = list(output_dir.rglob("*.safetensors"))
    if candidates:
        return max(candidates, key=lambda p: p.stat().st_mtime)

    return None


def find_sample_images(output_dir: Path) -> list[Path]:
    """Return a sorted list of sample images generated under ``output_dir``."""
    samples: list[Path] = []
    for pattern in ["*.png", "*.jpg", "*.jpeg", "*.webp"]:
        samples.extend(output_dir.rglob(pattern))
    return sorted(samples)
