# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Library-use LoRA trainer.

This package replaces the diffusers ``train_dreambooth_lora_*.py`` example
scripts we vendored earlier (they were removed before this snapshot, so the
"vendored scripts" mentioned in these docstrings are not in the repository)
with our own training loop that uses ``diffusers``, ``accelerate``, and
``peft`` as libraries instead of calling into upstream example scripts.
Motivation and architecture are documented in
``docs/decisions/007-diffusers-training-backend.md`` and
``docs/decisions/008-library-use-trainer-refactor.md``.

The package is structured as:

* ``adapters/`` — per-model-family code (Flux, Qwen-Image, ...). Each adapter
  is a subclass of ``ModelAdapter`` registered via ``@register_adapter``.
* ``dataset.py`` — direct image+caption loader (no ``load_dataset`` heuristics)
* ``losses.py`` — flow-matching loss + sigma helpers
* ``precache.py`` — VAE latent and text embedding precaching
* ``checkpoint.py`` — accelerator state save/load + LoRA weight save
* ``loop.py`` — the shared training loop that calls into a ``ModelAdapter``

The orchestrator (``containers/trainer/orchestrator.py``) imports
``trainer.loop.train`` and passes a resolved ``ModelAdapter`` instance.
Adapter-resolution lives in ``adapters/__init__.py`` via ``resolve_adapter``.
"""
