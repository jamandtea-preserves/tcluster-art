# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""LoRA registration script.

Downloads the trained .safetensors file from S3 to the EFS-mounted loras
directory and writes a registry JSON entry to S3 so the platform service
can discover and serve it.

Usage:
    python register.py \
        --lora-name "cyberpunk-character-v2" \
        --source "s3://bucket/outputs/cyberpunk-character-v2/final/" \
        --dest "/models/loras" \
        --dataset-id "abc-123" \
        --training-type "character" \
        --trigger-word "cybpnk" \
        --base-model "black-forest-labs/FLUX.1-dev" \
        --mlflow-run-id "run-uuid" \
        --training-params '{"steps": 2500, "learning_rate": 5e-5, "rank": 32}'
"""

import argparse
import hashlib
import json
import logging
import os
import sys
import uuid
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import urlparse

import boto3

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [%(levelname)s] %(message)s",
    handlers=[logging.StreamHandler(sys.stdout)],
)
logger = logging.getLogger(__name__)

IMAGE_EXTENSIONS = {".png", ".jpg", ".jpeg", ".webp"}


def parse_s3_uri(uri: str) -> tuple[str, str]:
    """Parse an S3 URI into (bucket, key_prefix) tuple."""
    parsed = urlparse(uri)
    if parsed.scheme != "s3":
        raise ValueError(f"Expected s3:// URI, got: {uri}")
    bucket = parsed.netloc
    key_prefix = parsed.path.lstrip("/")
    return bucket, key_prefix


def download_safetensors(s3_client, bucket: str, source_prefix: str, dest_path: Path) -> Path | None:
    """Download the .safetensors file from the S3 source to the local destination.

    Searches the source prefix for .safetensors files and downloads the first
    one found. Returns the local path of the downloaded file, or None if no
    safetensors file was found.
    """
    paginator = s3_client.get_paginator("list_objects_v2")
    safetensors_key = None

    for page in paginator.paginate(Bucket=bucket, Prefix=source_prefix.rstrip("/") + "/"):
        for obj in page.get("Contents", []):
            if obj["Key"].endswith(".safetensors"):
                safetensors_key = obj["Key"]
                break
        if safetensors_key:
            break

    if safetensors_key is None:
        logger.error("No .safetensors file found at s3://%s/%s", bucket, source_prefix)
        return None

    dest_path.parent.mkdir(parents=True, exist_ok=True)
    logger.info("Downloading s3://%s/%s -> %s", bucket, safetensors_key, dest_path)
    s3_client.download_file(bucket, safetensors_key, str(dest_path))
    return dest_path


def download_sample_images(s3_client, bucket: str, source_prefix: str) -> list[str]:
    """Find sample images in the S3 outputs and return their S3 URIs.

    Looks under the source prefix's sibling ``samples/`` directory.
    source_prefix is e.g. ``outputs/{name}/{workflow}/final/`` — we
    go up one level and look for ``samples/`` next to ``final/``.
    """
    # source_prefix is like "outputs/my-style/lora-training-123/final/"
    # We want "outputs/my-style/lora-training-123/samples/"
    base = source_prefix.rstrip("/").rsplit("/", 1)[0]  # remove "final"
    samples_prefix = f"{base}/samples/"
    paginator = s3_client.get_paginator("list_objects_v2")
    sample_uris = []

    for page in paginator.paginate(Bucket=bucket, Prefix=samples_prefix):
        for obj in page.get("Contents", []):
            key = obj["Key"]
            ext = os.path.splitext(key)[1].lower()
            if ext in IMAGE_EXTENSIONS:
                sample_uris.append(f"s3://{bucket}/{key}")

    logger.info("Found %d sample images under %s", len(sample_uris), samples_prefix)
    return sorted(sample_uris)


def get_file_size_mb(file_path: Path) -> float:
    """Get file size in megabytes, rounded to 1 decimal place."""
    size_bytes = file_path.stat().st_size
    return round(size_bytes / (1024 * 1024), 1)


def compute_sha256(file_path: Path) -> str:
    """Return the SHA256 hex digest of a file, reading in 1 MiB chunks.

    Large LoRA files (~100+ MB) are hashed in chunks to keep peak memory
    bounded. The digest is the content-addressed identity the evals/
    harness keys on — stable across
    re-registrations of the same trained weights.
    """
    h = hashlib.sha256()
    with open(file_path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def build_registry_entry(
    lora_name: str,
    trigger_word: str,
    base_model: str,
    training_type: str,
    dataset_id: str,
    mlflow_run_id: str,
    file_path_relative: str,
    file_size_mb: float,
    lora_hash: str,
    sample_images: list[str],
    training_params: dict,
) -> dict:
    """Build the LoRA registry JSON entry."""
    return {
        "id": str(uuid.uuid4()),
        "name": lora_name,
        "trigger_word": trigger_word,
        "base_model": base_model,
        "training_type": training_type,
        "dataset_id": dataset_id,
        "mlflow_run_id": mlflow_run_id,
        "file_path": file_path_relative,
        "file_size_mb": file_size_mb,
        "lora_hash": lora_hash,
        "created_at": datetime.now(timezone.utc).isoformat(),
        "status": "active",
        "sample_images": sample_images,
        "training_params": training_params,
        "metrics": {},
    }


def upload_registry_entry(s3_client, bucket: str, entry: dict) -> str:
    """Upload the registry JSON entry to S3.

    Returns the S3 key where the entry was stored.
    """
    registry_key = f"registry/{entry['id']}.json"
    logger.info("Uploading registry entry to s3://%s/%s", bucket, registry_key)
    s3_client.put_object(
        Bucket=bucket,
        Key=registry_key,
        Body=json.dumps(entry, indent=2),
        ContentType="application/json",
    )
    return registry_key


def register_in_mlflow(
    lora_name: str,
    base_model: str,
    trigger_word: str,
    training_type: str,
    dataset_id: str,
    file_path_relative: str,
    file_size_mb: float,
    lora_hash: str,
    mlflow_run_id: str,
) -> None:
    """Register the LoRA in the MLflow model registry via REST API.

    Creates or updates a registered model and adds a new version linked to
    the training run. Uses the MLflow REST API directly instead of the
    Python client's ``create_external_model`` / ``register_model`` because
    those code paths import ``pandas`` (via ``mlflow.models.utils``) which
    is not in our trainer container.

    Training the same LoRA name twice produces v1, v2, ... with each
    version linked back to its source run.
    """
    if not mlflow_run_id:
        logger.info("No MLflow run ID provided; skipping MLflow model registration")
        return

    tracking_uri = os.environ.get("MLFLOW_TRACKING_URI")
    if not tracking_uri:
        logger.info("MLFLOW_TRACKING_URI not set; skipping MLflow model registration")
        return

    import requests

    base = tracking_uri.rstrip("/")

    try:
        # Create or get the registered model
        resp = requests.post(
            f"{base}/api/2.0/mlflow/registered-models/create",
            json={"name": lora_name},
            timeout=10,
        )
        if resp.status_code == 200:
            logger.info("Created registered model: %s", lora_name)
        elif "RESOURCE_ALREADY_EXISTS" in resp.text:
            logger.info("Registered model already exists: %s", lora_name)
        else:
            resp.raise_for_status()

        # Set tags on the registered model
        model_tags = {
            "base_model": base_model,
            "trigger_word": trigger_word,
            "training_type": training_type,
        }
        for key, value in model_tags.items():
            requests.post(
                f"{base}/api/2.0/mlflow/registered-models/set-tag",
                json={"name": lora_name, "key": key, "value": value},
                timeout=10,
            )

        # Create a model version linked to the training run
        # source is the artifact URI for the run
        resp = requests.post(
            f"{base}/api/2.0/mlflow/model-versions/create",
            json={
                "name": lora_name,
                "source": f"mlflow-artifacts:/{mlflow_run_id}",
                "run_id": mlflow_run_id,
            },
            timeout=10,
        )
        resp.raise_for_status()
        version_data = resp.json().get("model_version", {})
        version = version_data.get("version", "?")

        # Set tags on the version
        version_tags = {
            "base_model": base_model,
            "trigger_word": trigger_word,
            "training_type": training_type,
            "lora_hash": lora_hash,
            "dataset_id": dataset_id,
            "efs_path": file_path_relative,
            "file_size_mb": f"{file_size_mb:.1f}",
        }
        for key, value in version_tags.items():
            requests.post(
                f"{base}/api/2.0/mlflow/model-versions/set-tag",
                json={"name": lora_name, "version": version, "key": key, "value": value},
                timeout=10,
            )

        logger.info(
            "Registered LoRA in MLflow model registry: %s v%s",
            lora_name, version,
        )
    except Exception:
        logger.warning(
            "Failed to register LoRA in MLflow model registry (S3 registry "
            "entry and EFS copy are unaffected)",
            exc_info=True,
        )


def main() -> None:
    parser = argparse.ArgumentParser(description="Register a trained LoRA in the platform")
    parser.add_argument("--lora-name", required=True, help="Name of the LoRA (used for filename and registry)")
    parser.add_argument(
        "--source",
        required=True,
        help="S3 URI to the final training output (e.g., s3://bucket/outputs/{name}/final/)",
    )
    parser.add_argument(
        "--dest",
        required=True,
        help="EFS destination directory (e.g., /models/loras)",
    )
    parser.add_argument("--dataset-id", required=True, help="ID of the training dataset")
    parser.add_argument(
        "--training-type",
        required=True,
        choices=["character", "style", "object"],
        help="Training type (character, style, object)",
    )
    parser.add_argument("--trigger-word", required=True, help="Trigger word for the LoRA")
    parser.add_argument("--base-model", required=True, help="Base model used for training")
    parser.add_argument("--mlflow-run-id", default="", help="MLflow run ID (if available)")
    parser.add_argument(
        "--training-params",
        default="{}",
        help="Training parameters as a JSON string",
    )
    args = parser.parse_args()

    # Parse training params JSON
    try:
        training_params = json.loads(args.training_params)
    except json.JSONDecodeError as e:
        logger.error("Invalid JSON in --training-params: %s", e)
        sys.exit(1)

    # Parse source S3 URI
    bucket, source_prefix = parse_s3_uri(args.source)
    s3_client = boto3.client("s3")

    # Create destination directory
    dest_dir = Path(args.dest)
    dest_dir.mkdir(parents=True, exist_ok=True)
    dest_file = dest_dir / f"{args.lora_name}.safetensors"

    # Download .safetensors from S3 to EFS
    logger.info("Downloading LoRA from s3://%s/%s to %s", bucket, source_prefix, dest_file)
    downloaded = download_safetensors(s3_client, bucket, source_prefix, dest_file)
    if downloaded is None:
        logger.error("Failed to download .safetensors file. Registration aborted.")
        sys.exit(1)

    # Get file size + content hash
    file_size_mb = get_file_size_mb(dest_file)
    lora_hash = compute_sha256(dest_file)
    logger.info("LoRA file: %s (%.1f MB, sha256=%s)", dest_file, file_size_mb, lora_hash)

    # Find sample images (look in the source prefix's sibling samples/ dir)
    sample_images = download_sample_images(s3_client, bucket, source_prefix)

    # Build registry entry
    file_path_relative = f"loras/{args.lora_name}.safetensors"
    entry = build_registry_entry(
        lora_name=args.lora_name,
        trigger_word=args.trigger_word,
        base_model=args.base_model,
        training_type=args.training_type,
        dataset_id=args.dataset_id,
        mlflow_run_id=args.mlflow_run_id,
        file_path_relative=file_path_relative,
        file_size_mb=file_size_mb,
        lora_hash=lora_hash,
        sample_images=sample_images,
        training_params=training_params,
    )

    # Upload registry entry to S3
    registry_key = upload_registry_entry(s3_client, bucket, entry)

    # Dual-write to MLflow's model registry (best-effort; S3 registry above
    # remains the source of truth).
    register_in_mlflow(
        lora_name=args.lora_name,
        base_model=args.base_model,
        trigger_word=args.trigger_word,
        training_type=args.training_type,
        dataset_id=args.dataset_id,
        file_path_relative=file_path_relative,
        file_size_mb=file_size_mb,
        lora_hash=lora_hash,
        mlflow_run_id=args.mlflow_run_id,
    )

    logger.info("Registration complete:")
    logger.info("  LoRA file: %s", dest_file)
    logger.info("  Registry: s3://%s/%s", bucket, registry_key)
    logger.info("  ID: %s", entry["id"])
    logger.info("  Name: %s", entry["name"])
    logger.info("  Trigger word: %s", entry["trigger_word"])
    logger.info("  Base model: %s", entry["base_model"])
    logger.info("  Size: %.1f MB", file_size_mb)


if __name__ == "__main__":
    main()
