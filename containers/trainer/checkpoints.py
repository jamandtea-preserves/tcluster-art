# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""S3 checkpoint resume and async upload.

Owns the background thread that watches ``output_dir`` for new checkpoint
directories and uploads them to S3, plus the symmetric functions that
discover and download a prior checkpoint on job start for resume.

Diffusers' accelerate-based checkpoint format is written to
``{output_dir}/checkpoint-{step}/`` directories during training. Each
directory contains the accelerator state + the LoRA weights.
"""

from __future__ import annotations

import logging
import shutil
import threading
from pathlib import Path

from dataset_io import parse_s3_uri, upload_directory_to_s3

logger = logging.getLogger(__name__)


def find_latest_checkpoint_s3(s3_client, bucket: str, output_s3_prefix: str) -> str | None:
    """Look for an existing S3 checkpoint prefix to resume from.

    Returns the S3 URI of the latest checkpoint directory, or None if no
    checkpoints are present under ``{output_s3_prefix}/checkpoints/``.
    """
    checkpoints_prefix = f"{output_s3_prefix}/checkpoints/"
    paginator = s3_client.get_paginator("list_objects_v2")

    checkpoint_dirs: set[str] = set()
    for page in paginator.paginate(Bucket=bucket, Prefix=checkpoints_prefix):
        for obj in page.get("Contents", []):
            relative = obj["Key"][len(checkpoints_prefix):]
            first = relative.split("/", 1)[0]
            if first:
                checkpoint_dirs.add(first)

    if not checkpoint_dirs:
        logger.info("No existing checkpoints found under %s", checkpoints_prefix)
        return None

    latest = sorted(checkpoint_dirs)[-1]
    checkpoint_uri = f"s3://{bucket}/{checkpoints_prefix}{latest}"
    logger.info("Found existing checkpoint: %s", checkpoint_uri)
    return checkpoint_uri


def download_checkpoint(s3_client, bucket: str, checkpoint_uri: str, local_dir: Path) -> Path:
    """Download every object under a checkpoint S3 prefix into ``local_dir``.

    Returns the local path of the downloaded checkpoint directory.
    """
    _, checkpoint_prefix = parse_s3_uri(checkpoint_uri)
    checkpoint_name = checkpoint_prefix.rstrip("/").rsplit("/", 1)[-1]
    local_checkpoint = local_dir / checkpoint_name
    local_checkpoint.mkdir(parents=True, exist_ok=True)

    paginator = s3_client.get_paginator("list_objects_v2")
    prefix_len = len(checkpoint_prefix.rstrip("/")) + 1
    for page in paginator.paginate(Bucket=bucket, Prefix=checkpoint_prefix):
        for obj in page.get("Contents", []):
            key = obj["Key"]
            relative = key[prefix_len:]
            if not relative:
                continue
            local_path = local_checkpoint / relative
            local_path.parent.mkdir(parents=True, exist_ok=True)
            s3_client.download_file(bucket, key, str(local_path))

    logger.info("Downloaded checkpoint to %s", local_checkpoint)
    return local_checkpoint


def find_local_resume_checkpoint(checkpoint_dir: Path) -> Path | None:
    """Find the latest locally-available checkpoint directory for non-rank-0.

    Non-rank-0 ranks don't query S3 — they inherit whatever rank 0 already
    downloaded into the shared container filesystem before writing the
    dataset-ready sentinel. This helper picks the newest subdirectory by
    name (checkpoint-{step} sorts correctly by step).
    """
    if not checkpoint_dir.exists():
        return None
    candidates = [p for p in checkpoint_dir.iterdir() if p.is_dir()]
    if not candidates:
        return None
    return sorted(candidates, key=lambda p: p.name)[-1]


# Default: keep the 2 most recent local checkpoints. Matches ai-toolkit's
# max_step_saves_to_keep pattern (4 is a common choice; we default lower because
# Flux accelerator state is ~24GB per checkpoint and disk is tight).
DEFAULT_MAX_LOCAL_CHECKPOINTS = 2


class CheckpointUploader:
    """Background thread that uploads new checkpoint dirs to S3 and cleans old ones.

    Monitors ``output_dir`` for subdirectories containing at least one
    ``.safetensors`` file, uploads each to
    ``s3://{bucket}/{output_s3_prefix}/checkpoints/{name}``, and deletes
    the oldest local checkpoints to stay under ``max_local_checkpoints``.

    S3 retains all checkpoints permanently (for resume-on-preemption);
    only the local disk copies are pruned.
    """

    def __init__(
        self,
        s3_client,
        bucket: str,
        output_s3_prefix: str,
        output_dir: Path,
        monitor_interval_seconds: int,
        max_local_checkpoints: int = DEFAULT_MAX_LOCAL_CHECKPOINTS,
    ) -> None:
        self._s3_client = s3_client
        self._bucket = bucket
        self._output_dir = output_dir
        self._interval = monitor_interval_seconds
        self._stop_event = threading.Event()
        self._thread: threading.Thread | None = None
        self._uploaded: set[str] = set()
        self._checkpoints_s3_prefix = f"{output_s3_prefix}/checkpoints"
        self._max_local = max_local_checkpoints

    def start(self) -> None:
        """Spawn the background polling thread."""
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def stop_and_join(self, timeout_s: float = 60.0) -> None:
        """Signal the thread to stop and wait up to ``timeout_s`` for it."""
        self._stop_event.set()
        if self._thread is not None:
            self._thread.join(timeout=timeout_s)

    def final_sweep(self) -> None:
        """Upload any checkpoint directory the periodic thread missed.

        Called by the orchestrator after training finishes successfully on
        rank 0, before the final safetensors upload.
        """
        if not self._output_dir.exists():
            return
        for item in self._output_dir.iterdir():
            if not item.is_dir():
                continue
            if not list(item.glob("*.safetensors")):
                continue
            if item.name not in self._uploaded:
                s3_prefix = f"{self._checkpoints_s3_prefix}/{item.name}"
                upload_directory_to_s3(self._s3_client, item, self._bucket, s3_prefix)
                self._uploaded.add(item.name)

    def _run(self) -> None:
        while not self._stop_event.is_set():
            self._stop_event.wait(timeout=self._interval)

            if not self._output_dir.exists():
                continue

            for item in self._output_dir.iterdir():
                if not item.is_dir():
                    continue
                if item.name in self._uploaded:
                    continue
                if not list(item.glob("*.safetensors")):
                    continue

                logger.info("Uploading checkpoint: %s", item.name)
                s3_prefix = f"{self._checkpoints_s3_prefix}/{item.name}"
                count = upload_directory_to_s3(
                    self._s3_client, item, self._bucket, s3_prefix
                )
                self._uploaded.add(item.name)
                logger.info("Checkpoint %s uploaded (%d files)", item.name, count)

            # Prune old local checkpoints after upload. Keep the most
            # recent N on disk for resume; delete the rest to free
            # ephemeral storage. S3 retains all copies.
            self._prune_local_checkpoints()

    def _prune_local_checkpoints(self) -> None:
        """Delete old local checkpoint dirs, keeping the newest ``max_local``."""
        if not self._output_dir.exists():
            return

        checkpoint_dirs = sorted(
            (d for d in self._output_dir.iterdir()
             if d.is_dir() and d.name.startswith("checkpoint-") and d.name in self._uploaded),
            key=lambda d: d.name,
        )

        if len(checkpoint_dirs) <= self._max_local:
            return

        to_delete = checkpoint_dirs[:-self._max_local]
        for d in to_delete:
            size_mb = sum(f.stat().st_size for f in d.rglob("*") if f.is_file()) / (1024 * 1024)
            shutil.rmtree(d)
            logger.info("Pruned local checkpoint %s (%.0f MB freed)", d.name, size_mb)


def start_checkpoint_uploader(
    s3_client,
    bucket: str,
    output_s3_prefix: str,
    output_dir: Path,
    monitor_interval_seconds: int,
) -> CheckpointUploader:
    """Construct and start a CheckpointUploader thread."""
    uploader = CheckpointUploader(
        s3_client, bucket, output_s3_prefix, output_dir, monitor_interval_seconds
    )
    uploader.start()
    return uploader
