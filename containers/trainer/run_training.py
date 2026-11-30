# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""LoRA training CLI entrypoint for the trainer container.

This file is intentionally thin. All logic lives in the top-level modules
alongside it (config.py, orchestrator.py, dataset_io.py, checkpoints.py,
distributed.py, mlflow_run.py, errors.py) and in the ``backends/`` package.
See ``backends/README.md`` for the architecture and for the "how to add a
new model family" guide.

The Argo WorkflowTemplate invokes this file with a fixed CLI contract:

    python3 run_training.py \\
        --dataset-s3-uri s3://bucket/datasets/{id} \\
        --base-model "Qwen/Qwen-Image" \\
        --trigger-word "cybpnk" \\
        --output-name "cyberpunk-character-v2" \\
        --steps 200 --lr 1e-4 --rank 16 --resolution 1024

That contract is load-bearing — changing it requires updates to the four
``gitops/platform/training/workflow-template*.yaml`` variants AND to
``platform-service/internal/service/training.go``'s ``Submit()`` builder.

Environment variables (read by TrainingConfig.from_cli_and_env):
    NUM_GPUS                - DDP world size (default 1)
    MLFLOW_TRACKING_URI     - MLflow server URL
    MLFLOW_EXPERIMENT_NAME  - MLflow experiment (default "lora-training")
    MLFLOW_UI_URL           - Browser-facing MLflow URL for the Argo output link
    ARGO_WORKFLOW_NAME      - Argo workflow name (tagged on the MLflow run)
    ARGO_WORKFLOW_NAMESPACE - Argo workflow namespace
    TORCH_COMPILE           - Set to "0" to disable torch.compile (default on)
"""

from __future__ import annotations

import argparse
import logging
import sys

from config import TrainingConfig
from errors import TrainerError
from orchestrator import main as run_orchestrator


def _parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="LoRA training entrypoint (diffusers backend)")
    p.add_argument("--dataset-s3-uri", required=True,
                   help="S3 URI of the dataset (e.g., s3://bucket/datasets/{id})")
    p.add_argument("--base-model", required=True,
                   help="Base model name (e.g., Qwen/Qwen-Image, black-forest-labs/FLUX.1-dev)")
    p.add_argument("--trigger-word", required=True, help="Trigger word for the LoRA")
    p.add_argument("--output-name", required=True,
                   help="Output LoRA name (used for S3 paths and filenames)")
    p.add_argument("--steps", type=int, default=1500, help="Number of training steps")
    p.add_argument("--lr", type=float, default=1e-4, help="Learning rate")
    p.add_argument("--rank", type=int, default=16, help="LoRA rank")
    p.add_argument("--resolution", type=int, default=1024, help="Training resolution")
    p.add_argument("--sample-prompts", type=str, default="",
                   help="JSON list of prompts for sample generation during training")
    p.add_argument("--sample-interval", type=int, default=0,
                   help="Generate samples every N steps (0 = disabled)")
    return p.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    _suppress_known_upstream_warnings()
    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s [%(name)s] %(levelname)s: %(message)s",
        handlers=[logging.StreamHandler(sys.stdout)],
    )
    args = _parse_args(argv)
    config = TrainingConfig.from_cli_and_env(args)
    try:
        run_orchestrator(config)
        return 0
    except TrainerError as e:
        logging.error("training failed: %s: %s", type(e).__name__, e)
        return 1


def _suppress_known_upstream_warnings() -> None:
    """Filter out FutureWarnings from upstream libraries we can't fix.

    These are warnings about deprecated PyTorch internals being called by
    libraries we depend on but don't own. Each is a `FutureWarning` (so
    Python prints it on every call by default, not just once) and each
    has been filed/known upstream but not yet released.

    Filters are deliberately narrow: they match by message regex AND
    module pattern, so unrelated FutureWarnings still surface. If you
    add a new entry here, file the upstream issue first and link it
    in the comment so we know when it can be removed.

    Active filters
    --------------

    1. `bitsandbytes._check_is_size`
       BnB's `quantize_blockwise` and `_gemv_4bit_impl` (in
       `bitsandbytes/backends/cuda/ops.py:526` and `:559`) call
       `torch._check_is_size(blocksize)` to validate input. PyTorch
       deprecated `_check_is_size` in favor of `_check(i >= 0)` and
       emits a FutureWarning on every call. With Qwen NF4 training,
       the function is called many times per training step, producing
       thousands of identical lines per training run. BnB main as of
       2026-04-14 still uses the old API; bumping the pin doesn't
       help. Suppressing here lets us keep the pinned version while
       waiting for an upstream fix. Re-check on every BnB pin bump:
       if `bitsandbytes/backends/cuda/ops.py` no longer references
       `_check_is_size`, this filter can be removed.
    """
    import warnings

    warnings.filterwarnings(
        "ignore",
        message=r"_check_is_size will be removed.*",
        category=FutureWarning,
        module=r"bitsandbytes(\..*)?",
    )


if __name__ == "__main__":
    sys.exit(main())
