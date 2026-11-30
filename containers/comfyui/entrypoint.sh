#!/bin/bash
# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Ensure shared model directories exist on the volume
for dir in checkpoints loras vae controlnet clip upscale_models embeddings text_encoders diffusion_models model_patches; do
    mkdir -p "/models/$dir"
done

# HACK: point latent_upscale_models at the regular upscale_models dir so already-synced
# upscalers are visible without a separate sync target.
# TODO: do this properly — add `latent_upscale_models` to the model-dir loop above and
# in the Containerfile symlink loop, give it its own /models/<dir> on the PVC, and add
# a sync target in the downloader so models intended only for latent upscaling don't
# pollute the regular upscale_models bucket.
rm -rf /app/models/latent_upscale_models
ln -s /models/upscale_models /app/models/latent_upscale_models

# Symlink workspace custom nodes
if [ -d /workspace/custom_nodes ]; then
    for node_dir in /workspace/custom_nodes/*/; do
        node_name=$(basename "$node_dir")
        if [ ! -e "/app/custom_nodes/$node_name" ]; then
            ln -s "$node_dir" "/app/custom_nodes/$node_name"
            echo "Linked workspace custom node: $node_name"
        fi
    done
fi

# Ensure symlink targets exist and seed default input files (e.g. example.png)
mkdir -p /workspace/output /workspace/user /models/input
cp -n /defaults/input/* /models/input/ 2>/dev/null || true

cd /app

COMFYUI_MODE="${COMFYUI_MODE:-dev}"

# COMFYUI_EXTRA_ARGS allows per-pool CLI flag overrides via the
# Deployment env (e.g., --highvram, --reserve-vram 5). Falls back to
# --highvram by default in API mode — keeps models resident in VRAM
# between prompts, eliminating the 30-45s UNET reload per job that
# occurs in the default NORMAL_VRAM mode. See design doc 017.
COMFYUI_EXTRA_ARGS="${COMFYUI_EXTRA_ARGS:---highvram}"

if [ "$COMFYUI_MODE" = "api" ]; then
    echo "Starting ComfyUI in API mode (extra args: ${COMFYUI_EXTRA_ARGS})..."
    exec python3 main.py --listen 0.0.0.0 --port 8188 --disable-auto-launch ${COMFYUI_EXTRA_ARGS}
else
    echo "Starting ComfyUI in dev mode..."
    exec python3 main.py --listen 0.0.0.0 --port 8188
fi
