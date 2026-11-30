# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""DDP rank detection, sentinel coordination, and accelerate self-exec.

Owns the load-bearing multi-GPU launch dance: when ``NUM_GPUS > 1`` the
trainer self-execs under ``accelerate launch`` so each child process comes
back into ``main()`` with RANK / LOCAL_RANK / WORLD_SIZE populated. The
self-exec MUST run before any torch/CUDA state is created in the parent
process, so the orchestrator calls ``maybe_self_exec`` first thing.

Rank 0 downloads the dataset to the shared container filesystem and writes
a sentinel file; other ranks block on that sentinel before calling into
the backend. We avoid initializing torch.distributed ourselves — accelerate
does that when the backend calls ``accelerator.prepare(...)``.
"""

from __future__ import annotations

import logging
import os
import sys
import time
from pathlib import Path

from errors import DatasetReadyTimeoutError

logger = logging.getLogger(__name__)


def detect_rank() -> tuple[int, int, bool]:
    """Return ``(rank, world_size, is_main)`` from environment variables.

    ``accelerate launch`` sets RANK / LOCAL_RANK / WORLD_SIZE before execing
    each child process. For single-GPU runs none of these are set and we
    behave as rank 0 of world size 1 — identical to the pre-multi-GPU code
    path.
    """
    rank = int(os.environ.get("RANK", "0"))
    world_size = int(os.environ.get("WORLD_SIZE", "1"))
    is_main = rank == 0
    return rank, world_size, is_main


def write_dataset_ready_sentinel(sentinel: Path) -> None:
    """Write the sentinel file signaling that rank-0 dataset prep is complete.

    Called by the orchestrator on rank 0 AFTER the dataset has been fully
    downloaded and ``metadata.jsonl`` written. Non-rank-0 ranks poll for
    this file before joining the training loop.
    """
    sentinel.parent.mkdir(parents=True, exist_ok=True)
    sentinel.write_text("ok\n", encoding="utf-8")


def wait_for_dataset_ready(sentinel: Path, timeout_s: int) -> None:
    """Block until rank 0 writes the dataset-ready sentinel.

    Used by non-rank-0 processes under ``accelerate launch`` so they don't
    race rank 0's S3 download. All ranks share the same container filesystem
    (single-machine DDP), so a file sentinel is sufficient and avoids
    initializing ``torch.distributed`` before accelerate does.
    """
    deadline = time.monotonic() + timeout_s
    while not sentinel.exists():
        if time.monotonic() > deadline:
            raise DatasetReadyTimeoutError(
                f"Timed out after {timeout_s}s waiting for dataset sentinel {sentinel}. "
                "Rank 0 may have failed its S3 download — check its logs."
            )
        time.sleep(2)


def maybe_self_exec(num_gpus: int) -> None:
    """Re-exec under ``accelerate launch`` when NUM_GPUS > 1.

    Single-GPU runs (NUM_GPUS==1) no-op. Multi-GPU runs set the
    ``ACCELERATE_LAUNCHED`` sentinel env var and ``os.execvp`` themselves
    under ``accelerate launch --num_processes={num_gpus} --num_machines=1``.
    The sentinel prevents infinite recursion — after re-exec the children
    come back into the same main() with the sentinel set and the block is
    skipped.

    IMPORTANT: must run before any CUDA context is created. Call this at
    the very top of the orchestrator's main() before touching torch.
    """
    if num_gpus <= 1:
        return
    if os.environ.get("ACCELERATE_LAUNCHED") == "1":
        return

    # Defensive bounds check. platform-service already validates num_gpus
    # against the same set (1, 2, 4, 8) before submitting the workflow,
    # but a misconfigured WorkflowTemplate or a manual `argo submit` with
    # NUM_GPUS=999 would otherwise produce a confusing accelerate error
    # ("invalid number of processes") rather than a clear validation
    # message at the trainer entrypoint.
    if not (1 <= num_gpus <= 8):
        raise ValueError(
            f"NUM_GPUS={num_gpus} is out of range. Valid values are 1, 2, 4, or 8 "
            "(matching the lora-training* WorkflowTemplate variants)."
        )

    os.environ["ACCELERATE_LAUNCHED"] = "1"
    cmd = [
        "accelerate",
        "launch",
        "--num_processes",
        str(num_gpus),
        "--num_machines",
        "1",
        "--mixed_precision",
        "no",
        "--dynamo_backend",
        "no",
        sys.argv[0],
        *sys.argv[1:],
    ]
    logger.info("NUM_GPUS=%d — relaunching under accelerate: %s", num_gpus, " ".join(cmd))
    os.execvp(cmd[0], cmd)
    # unreachable; os.execvp replaces the process image
