# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Typed exception hierarchy for the LoRA trainer.

Narrow, explicit types raised at specific failure points so the thin CLI
entrypoint in run_training.py can catch them with one ``except TrainerError``
and log a structured summary instead of a bare stack trace.
"""


class TrainerError(Exception):
    """Base class for all trainer errors."""


class UnsupportedModelError(TrainerError):
    """Raised when no registered backend matches the requested base model."""


class CheckpointResumeError(TrainerError):
    """Raised when resuming from an S3 checkpoint fails."""


class DatasetReadyTimeoutError(TrainerError):
    """Raised when a non-rank-0 process times out waiting for the sentinel."""


class DatasetEmptyError(TrainerError):
    """Raised when the downloaded dataset contains no images."""
