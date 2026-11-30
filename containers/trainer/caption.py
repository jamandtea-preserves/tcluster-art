# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""JoyCaption auto-captioning script for LoRA training datasets.

Downloads images from S3, generates captions using JoyCaption (LLaVA-based),
and uploads caption .txt files back to S3. Supports character, style, and
object captioning modes with mode-specific prompts.

Usage:
    python caption.py \
        --dataset-s3-uri s3://bucket/datasets/{id} \
        --mode character \
        --trigger-word "cybpnk"
"""

import argparse
import logging
import os
import sys
import tempfile
from pathlib import Path
from urllib.parse import urlparse

import boto3
import torch
from PIL import Image
from transformers import AutoProcessor, LlavaForConditionalGeneration

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [%(levelname)s] %(message)s",
    handlers=[logging.StreamHandler(sys.stdout)],
)
logger = logging.getLogger(__name__)

JOYCAPTION_MODEL = "fancyfeast/llama-joycaption-beta-one-hf-llava"
IMAGE_EXTENSIONS = {".jpg", ".jpeg", ".png", ".webp", ".bmp", ".tiff", ".tif"}


def parse_s3_uri(uri: str) -> tuple[str, str]:
    """Parse an S3 URI into (bucket, key_prefix) tuple."""
    parsed = urlparse(uri)
    if parsed.scheme != "s3":
        raise ValueError(f"Expected s3:// URI, got: {uri}")
    bucket = parsed.netloc
    key_prefix = parsed.path.lstrip("/")
    return bucket, key_prefix


def build_caption_prompt(mode: str, trigger_word: str) -> str:
    """Build the captioning instruction prompt based on training mode."""
    prompts = {
        "character": (
            f"Write a short caption for this image for use in AI training. "
            f"Do not describe the person's unchangeable physical features like "
            f"eye color, hair color, or body type. Refer to the subject as "
            f"'{trigger_word}'."
        ),
        "style": (
            "Write a short caption focusing on the artistic style, technique, "
            "lighting, color palette, and composition of this image."
        ),
        "object": (
            f"Write a short caption describing the main object in this image. "
            f"Refer to it as '{trigger_word}'."
        ),
    }
    if mode not in prompts:
        raise ValueError(f"Unknown captioning mode: {mode}. Must be one of: {list(prompts.keys())}")
    return prompts[mode]


def download_images_from_s3(s3_client, bucket: str, prefix: str, local_dir: Path) -> list[Path]:
    """Download all images from an S3 prefix to a local directory.

    Returns a list of local file paths for downloaded images.
    """
    images_prefix = prefix.rstrip("/") + "/images/"
    local_dir.mkdir(parents=True, exist_ok=True)

    paginator = s3_client.get_paginator("list_objects_v2")
    downloaded = []

    for page in paginator.paginate(Bucket=bucket, Prefix=images_prefix):
        for obj in page.get("Contents", []):
            key = obj["Key"]
            filename = os.path.basename(key)
            if not filename:
                continue
            ext = os.path.splitext(filename)[1].lower()
            if ext not in IMAGE_EXTENSIONS:
                logger.debug("Skipping non-image file: %s", key)
                continue

            local_path = local_dir / filename
            logger.info("Downloading s3://%s/%s -> %s", bucket, key, local_path)
            s3_client.download_file(bucket, key, str(local_path))
            downloaded.append(local_path)

    logger.info("Downloaded %d images from s3://%s/%s", len(downloaded), bucket, images_prefix)
    return sorted(downloaded)


def upload_captions_to_s3(s3_client, bucket: str, prefix: str, captions_dir: Path) -> int:
    """Upload all .txt caption files from a local directory to S3.

    Returns the number of files uploaded.
    """
    captions_prefix = prefix.rstrip("/") + "/captions/"
    uploaded = 0

    for txt_file in sorted(captions_dir.glob("*.txt")):
        s3_key = captions_prefix + txt_file.name
        logger.info("Uploading %s -> s3://%s/%s", txt_file, bucket, s3_key)
        s3_client.upload_file(str(txt_file), bucket, s3_key)
        uploaded += 1

    logger.info("Uploaded %d caption files to s3://%s/%s", uploaded, bucket, captions_prefix)
    return uploaded


def load_joycaption_model(device: str) -> tuple:
    """Load the JoyCaption model and processor.

    Returns (model, processor) tuple.
    """
    logger.info("Loading JoyCaption model: %s", JOYCAPTION_MODEL)
    processor = AutoProcessor.from_pretrained(JOYCAPTION_MODEL)
    # bfloat16 is the native dtype of the LLM used in JoyCaption (Llama 3.1).
    # device_map=0 loads the model into the first GPU.
    model = LlavaForConditionalGeneration.from_pretrained(
        JOYCAPTION_MODEL,
        torch_dtype=torch.bfloat16,
        device_map=0,
    )
    model.eval()
    logger.info("JoyCaption model loaded on device: %s", device)
    return model, processor


def generate_caption(
    model: LlavaForConditionalGeneration,
    processor: AutoProcessor,
    image: Image.Image,
    prompt: str,
) -> str:
    """Generate a caption for a single image using the JoyCaption model.

    The model uses a chat-template conversation format. JoyCaption's chat
    template expects plain-string content (not the multi-modal list format
    used by some other LLaVA models). The image is passed separately to the
    processor, which inserts the image tokens automatically.

    WARNING (from upstream): HF's handling of chat templates on LLaVA models
    is fragile. This specific combination of processor.apply_chat_template()
    and processor() works, but other combinations may produce duplicate <bos>
    tokens that degrade output quality.
    """
    conversation = [
        {
            "role": "system",
            "content": "You are a helpful image captioner.",
        },
        {
            "role": "user",
            "content": prompt,
        },
    ]

    # tokenize=False returns a plain string; the processor() call below
    # handles tokenisation together with image preprocessing.
    convo_string = processor.apply_chat_template(
        conversation, tokenize=False, add_generation_prompt=True
    )
    assert isinstance(convo_string, str)

    inputs = processor(
        text=[convo_string], images=[image], return_tensors="pt"
    ).to(model.device)
    inputs["pixel_values"] = inputs["pixel_values"].to(torch.bfloat16)

    with torch.no_grad():
        output_ids = model.generate(
            **inputs,
            max_new_tokens=256,
            do_sample=True,
            suppress_tokens=None,
            use_cache=True,
            temperature=0.6,
            top_p=0.9,
        )

    # Decode only the newly generated tokens (skip the input prompt tokens)
    generate_ids = output_ids[0][inputs["input_ids"].shape[1]:]
    caption = processor.tokenizer.decode(
        generate_ids, skip_special_tokens=True, clean_up_tokenization_spaces=False
    )
    return caption.strip()


def caption_dataset(
    images_dir: Path,
    captions_dir: Path,
    mode: str,
    trigger_word: str,
) -> int:
    """Caption all images in a directory and write .txt sidecar files.

    Returns the number of images captioned.
    """
    image_files = sorted(
        f for f in images_dir.iterdir()
        if f.suffix.lower() in IMAGE_EXTENSIONS
    )

    if not image_files:
        logger.warning("No images found in %s", images_dir)
        return 0

    total = len(image_files)
    logger.info("Found %d images to caption (mode=%s, trigger_word=%s)", total, mode, trigger_word)

    device = "cuda" if torch.cuda.is_available() else "cpu"
    if device == "cpu":
        logger.warning("No GPU detected. Captioning will be very slow on CPU.")

    model, processor = load_joycaption_model(device)
    prompt = build_caption_prompt(mode, trigger_word)
    captions_dir.mkdir(parents=True, exist_ok=True)

    captioned = 0
    for idx, image_path in enumerate(image_files, start=1):
        try:
            image = Image.open(image_path).convert("RGB")
            raw_caption = generate_caption(model, processor, image, prompt)

            # Prepend trigger word to every caption for training
            caption = f"{trigger_word}, {raw_caption}"

            caption_filename = image_path.stem + ".txt"
            caption_path = captions_dir / caption_filename
            caption_path.write_text(caption, encoding="utf-8")

            captioned += 1
            logger.info("[%d/%d] Captioned %s: %s", idx, total, image_path.name, caption[:80])
        except Exception:
            logger.exception("Failed to caption %s", image_path.name)

    logger.info("Captioning complete: %d/%d images captioned", captioned, total)
    return captioned


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Auto-caption training images using JoyCaption"
    )
    parser.add_argument(
        "--dataset-s3-uri",
        required=True,
        help="S3 URI of the dataset (e.g., s3://bucket/datasets/{id})",
    )
    parser.add_argument(
        "--mode",
        required=True,
        choices=["character", "style", "object"],
        help="Captioning mode: character (omit physical traits), style (artistic focus), object (describe object)",
    )
    parser.add_argument(
        "--trigger-word",
        required=True,
        help="Trigger word to use in captions (prepended to every caption)",
    )
    args = parser.parse_args()

    bucket, prefix = parse_s3_uri(args.dataset_s3_uri)
    logger.info("Dataset: s3://%s/%s (mode=%s, trigger=%s)", bucket, prefix, args.mode, args.trigger_word)

    s3_client = boto3.client("s3")

    with tempfile.TemporaryDirectory(prefix="caption_") as tmpdir:
        tmpdir_path = Path(tmpdir)
        images_dir = tmpdir_path / "images"
        captions_dir = tmpdir_path / "captions"

        # Download images from S3
        image_files = download_images_from_s3(s3_client, bucket, prefix, images_dir)
        if not image_files:
            logger.error("No images found at s3://%s/%s/images/. Nothing to caption.", bucket, prefix)
            sys.exit(1)

        # Generate captions
        captioned_count = caption_dataset(images_dir, captions_dir, args.mode, args.trigger_word)
        if captioned_count == 0:
            logger.error("No images were successfully captioned.")
            sys.exit(1)

        # Upload captions back to S3
        uploaded_count = upload_captions_to_s3(s3_client, bucket, prefix, captions_dir)
        logger.info(
            "Done. %d images captioned, %d caption files uploaded to s3://%s/%s/captions/",
            captioned_count,
            uploaded_count,
            bucket,
            prefix,
        )


if __name__ == "__main__":
    main()
