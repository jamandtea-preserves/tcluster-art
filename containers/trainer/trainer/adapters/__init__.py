# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Model family adapters.

Importing this package self-registers every adapter with the resolver.
Adding a new model family is three steps:

1. Create ``trainer/adapters/<family>.py`` with a subclass of
   ``ModelAdapter`` decorated ``@register_adapter``.
2. Add ``from . import <family> as _<family>`` to this file.
3. Verify with ``resolve_adapter('<base_model_name>')``.

No changes to ``loop.py``, ``orchestrator.py``, ``run_training.py``,
or ``platform-service/`` are required.
"""

from .base import (
    AdapterInputs,
    LoadedModels,
    ModelAdapter,
    PromptEncoding,
    UnsupportedModelError,
    register_adapter,
    resolve_adapter,
)

# Self-register adapters (order matters: more-specific first)
from . import qwen_image as _qwen_image  # noqa: F401
from . import flux as _flux  # noqa: F401

__all__ = [
    "AdapterInputs",
    "LoadedModels",
    "ModelAdapter",
    "PromptEncoding",
    "UnsupportedModelError",
    "register_adapter",
    "resolve_adapter",
]
