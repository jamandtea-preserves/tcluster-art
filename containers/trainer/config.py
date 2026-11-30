# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Training run configuration.

All of the knobs a single LoRA training job needs, collected in one frozen
dataclass. Constructed once at the CLI boundary in run_training.py and
passed immutably through orchestrator.main() and the backend layer.

Replaces the scattered argparse.Namespace + os.environ reads that the prior
run_training.py monolith made throughout its ~450-line main() function.
"""

from __future__ import annotations

import argparse
import os
from dataclasses import dataclass, field
from pathlib import Path


@dataclass(frozen=True)
class TrainingConfig:
    """Everything one LoRA training job needs.

    CLI fields come from argparse; environment fields are read once from
    os.environ at construction time. The derived-path fields have sensible
    defaults that can be overridden in tests.
    """

    # ----- from CLI -----
    dataset_s3_uri: str
    base_model: str
    trigger_word: str
    output_name: str
    steps: int
    lr: float
    lora_rank: int
    resolution: int

    # ----- from environment -----
    num_gpus: int
    mlflow_tracking_uri: str | None
    mlflow_experiment_name: str
    mlflow_ui_url: str | None
    argo_workflow_name: str | None
    argo_workflow_namespace: str | None

    # ----- derived paths / constants -----
    dataset_dir: Path = field(default=Path("/tmp/dataset"))
    output_dir: Path = field(default=Path("/tmp/output"))
    checkpoint_dir: Path = field(default=Path("/tmp/checkpoints"))
    dataset_ready_sentinel: Path = field(default=Path("/tmp/dataset/.ready"))
    checkpoint_save_interval: int = 500
    checkpoint_monitor_interval_seconds: int = 30
    dataset_ready_timeout_seconds: int = 600
    sample_prompts: list[str] = field(default_factory=list)
    sample_interval: int = 0  # 0 = disabled

    @property
    def output_s3_prefix(self) -> str:
        """S3 prefix for this run's outputs, namespaced by workflow.

        Each Argo workflow gets its own S3 subdirectory so that retraining
        the same LoRA name doesn't overwrite the previous run's checkpoints.
        Argo retries reuse the same workflow name, so resume-on-preemption
        still finds its own checkpoints.

        Falls back to flat ``outputs/{output_name}`` when ARGO_WORKFLOW_NAME
        is unset (local dev/testing).
        """
        if self.argo_workflow_name:
            return f"outputs/{self.output_name}/{self.argo_workflow_name}"
        return f"outputs/{self.output_name}"

    @classmethod
    def from_cli_and_env(cls, args: argparse.Namespace) -> TrainingConfig:
        """Construct a TrainingConfig from parsed CLI args + os.environ.

        The CLI flag ``--rank`` maps to ``lora_rank`` here — the rest are
        one-to-one. NUM_GPUS defaults to 1 (single-process path) and
        MLFLOW_EXPERIMENT_NAME defaults to ``lora-training`` when unset.
        """
        import json as _json

        # Parse sample_prompts from JSON string (Argo params are strings)
        sample_prompts_raw = getattr(args, "sample_prompts", "") or ""
        if sample_prompts_raw.strip():
            try:
                sample_prompts = _json.loads(sample_prompts_raw)
                if isinstance(sample_prompts, str):
                    sample_prompts = [sample_prompts]
            except _json.JSONDecodeError:
                sample_prompts = [sample_prompts_raw]
        else:
            sample_prompts = []

        return cls(
            dataset_s3_uri=args.dataset_s3_uri,
            base_model=args.base_model,
            trigger_word=args.trigger_word,
            output_name=args.output_name,
            steps=args.steps,
            lr=args.lr,
            lora_rank=args.rank,
            resolution=args.resolution,
            num_gpus=int(os.environ.get("NUM_GPUS", "1")),
            mlflow_tracking_uri=os.environ.get("MLFLOW_TRACKING_URI") or None,
            mlflow_experiment_name=os.environ.get("MLFLOW_EXPERIMENT_NAME") or "lora-training",
            mlflow_ui_url=os.environ.get("MLFLOW_UI_URL") or None,
            argo_workflow_name=os.environ.get("ARGO_WORKFLOW_NAME") or None,
            argo_workflow_namespace=os.environ.get("ARGO_WORKFLOW_NAMESPACE") or None,
            sample_prompts=sample_prompts,
            sample_interval=getattr(args, "sample_interval", 0) or 0,
        )
