# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""LoRA training orchestrator.

Owns the end-to-end training job flow:

1. Self-exec under ``accelerate launch`` if NUM_GPUS > 1.
2. Detect DDP rank, resolve the model adapter.
3. Rank-0: clean working dirs, download dataset + captions from S3,
   ensure caption sidecars, optionally resume from the latest S3
   checkpoint, write the dataset-ready sentinel.
4. Non-rank-0: wait on the sentinel, pick up any local resume checkpoint.
5. Enter the MLflow run context (rank-0-gated), start the async checkpoint
   uploader, invoke trainer.loop.train().
6. On success: final checkpoint sweep, upload final safetensors + sample
   images to S3, log MLflow artifacts, mark the run FINISHED.
7. On failure: stop the uploader, mark the run FAILED, re-raise.

The orchestrator never imports torch, diffusers, or peft. Those are loaded
lazily inside the trainer library when train() is called. Keeping the
orchestrator's imports light means distributed.maybe_self_exec() can re-exec
before any CUDA state is built in the parent process.
"""

from __future__ import annotations

import logging
import os
import shutil

import boto3

from checkpoints import (
    download_checkpoint,
    find_latest_checkpoint_s3,
    find_local_resume_checkpoint,
    start_checkpoint_uploader,
)
from config import TrainingConfig
from dataset_io import download_dataset, ensure_caption_sidecars, parse_s3_uri
from distributed import (
    detect_rank,
    maybe_self_exec,
    wait_for_dataset_ready,
    write_dataset_ready_sentinel,
)
from errors import DatasetEmptyError
from mlflow_run import MLflowRun

logger = logging.getLogger(__name__)


def main(config: TrainingConfig) -> None:
    """Run one LoRA training job end-to-end.

    Raises a ``TrainerError`` subclass on any failure the thin CLI entry
    point should log and exit 1 for. Other exceptions propagate as-is so
    stack traces are visible in the pod logs for unexpected failures.
    """
    # Must run before any torch/CUDA state is built in the parent process —
    # os.execvp replaces the process image on multi-GPU.
    maybe_self_exec(config.num_gpus)

    rank, world_size, is_main = detect_rank()
    if world_size > 1:
        logger.info("DDP rank %d/%d (main_process=%s)", rank, world_size, is_main)

    from trainer.adapters import resolve_adapter
    adapter = resolve_adapter(config.base_model)
    logger.info(
        "resolved adapter: %s variant=%s base_model=%s",
        adapter.name,
        adapter.variant(config.base_model),
        config.base_model,
    )

    bucket, dataset_prefix = parse_s3_uri(config.dataset_s3_uri)
    dataset_id = os.path.basename(dataset_prefix.rstrip("/"))
    s3_client = boto3.client("s3")

    # ---------- rank-0 dataset prep, non-rank-0 sentinel wait ----------
    image_count = 0
    resume_checkpoint = None
    resumed_from_uri = "none"

    if is_main:
        _prepare_working_dirs(config)
        image_count = download_dataset(s3_client, bucket, dataset_prefix, config.dataset_dir)
        if image_count == 0:
            raise DatasetEmptyError(
                f"No images found under {config.dataset_s3_uri}. Cannot train."
            )
        pairs = ensure_caption_sidecars(config.dataset_dir, config.trigger_word)
        if pairs == 0:
            raise DatasetEmptyError(
                f"No image+caption pairs in {config.dataset_dir} after processing "
                f"{image_count} images. Re-run with auto-caption enabled."
            )

        checkpoint_uri = find_latest_checkpoint_s3(s3_client, bucket, config.output_s3_prefix)
        if checkpoint_uri is not None:
            logger.info("Resuming from checkpoint: %s", checkpoint_uri)
            config.checkpoint_dir.mkdir(parents=True, exist_ok=True)
            resume_checkpoint = download_checkpoint(
                s3_client, bucket, checkpoint_uri, config.checkpoint_dir
            )
            resumed_from_uri = checkpoint_uri

        write_dataset_ready_sentinel(config.dataset_ready_sentinel)
    else:
        logger.info("rank=%d waiting for dataset-ready sentinel", rank)
        wait_for_dataset_ready(
            config.dataset_ready_sentinel, config.dataset_ready_timeout_seconds
        )
        logger.info("rank=%d sentinel seen, joining training", rank)
        resume_checkpoint = find_local_resume_checkpoint(config.checkpoint_dir)

    # ---------- Qwen NF4 config (if needed) ----------
    bnb_quantization_config_path = None
    if adapter.name == "qwen_image":
        from trainer.adapters.qwen_image import write_nf4_config_json
        bnb_quantization_config_path = write_nf4_config_json(config.output_dir)

    # ---------- MLflow lifecycle + training ----------
    with MLflowRun(
        config=config,
        backend_name=adapter.name,
        world_size=world_size,
        image_count=image_count,
        dataset_id=dataset_id,
        resumed_from=resumed_from_uri,
        is_main=is_main,
        s3_client=s3_client,
        bucket=bucket,
    ) as mlflow_run:
        uploader = None
        if is_main:
            uploader = start_checkpoint_uploader(
                s3_client=s3_client,
                bucket=bucket,
                output_s3_prefix=config.output_s3_prefix,
                output_dir=config.output_dir,
                monitor_interval_seconds=config.checkpoint_monitor_interval_seconds,
            )

        try:
            from trainer.adapters import AdapterInputs
            inputs = AdapterInputs(
                base_model=config.base_model,
                dataset_dir=config.dataset_dir,
                output_dir=config.output_dir,
                trigger_word=config.trigger_word,
                output_name=config.output_name,
                steps=config.steps,
                lr=config.lr,
                lora_rank=config.lora_rank,
                resolution=config.resolution,
                num_gpus=config.num_gpus,
                resume_checkpoint=resume_checkpoint,
                mixed_precision="bf16",
                bnb_quantization_config_path=bnb_quantization_config_path,
                gradient_checkpointing=True,
                gradient_accumulation_steps=1,
                checkpointing_steps=config.checkpoint_save_interval,
                sample_prompts=config.sample_prompts or _default_sample_prompts(config.trigger_word),
                sample_interval=config.sample_interval,
            )

            logger.info(
                "starting training: adapter=%s steps=%d lr=%s rank=%d world_size=%d",
                adapter.name, config.steps, config.lr, config.lora_rank, world_size,
            )

            from trainer.loop import train
            train(inputs, adapter)

        except BaseException:
            logger.exception("training failed")
            mlflow_run.mark_failed()
            raise
        finally:
            if uploader is not None:
                uploader.stop_and_join()

        # Training succeeded on all ranks. Rank 0 finalizes outputs.
        if is_main:
            if uploader is not None:
                uploader.final_sweep()
            mlflow_run.finalize(config.output_dir, config.output_name, config.output_s3_prefix)
        else:
            logger.info("rank=%d training complete, exiting", rank)


def _default_sample_prompts(trigger_word: str) -> list[str]:
    """Build default sample prompts with neutral, everyday subjects.

    Prompts describe subjects only — no style language. The trigger word
    activates the LoRA's learned style; keeping prompts neutral lets us
    see whether the style is actually transferring vs coming from the prompt.
    """
    tw = trigger_word
    return [
        f"{tw}, a lighthouse on a rocky cliff at sunset, waves breaking below",
        f"{tw}, a bowl of fruit on a wooden kitchen table, soft morning light",
        f"{tw}, a city street at night with neon signs reflected in the rain",
        f"{tw}, a portrait of an old fisherman in a knitted sweater, close-up",
    ]


def _prepare_working_dirs(config: TrainingConfig) -> None:
    """Clean and recreate the dataset and output directories on rank 0."""
    for d in (config.dataset_dir, config.output_dir):
        if d.exists():
            shutil.rmtree(d)
        d.mkdir(parents=True)
