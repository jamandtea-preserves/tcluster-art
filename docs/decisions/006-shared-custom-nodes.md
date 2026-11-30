# Design: Shared Custom Nodes for Production Pools

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Option A landed: nodes are baked into the image and resolved in one `uv` pass against `constraints.txt`, and `install.py` scripts run at build time. The lockfile and multi-stage build steps were not built, and node clones are not yet pinned to commits.

## Problem

When a user develops a workflow in their dev workspace using custom nodes, those nodes are available because the workspace PVC (`/workspace/custom_nodes/`) is symlinked into `/app/custom_nodes/` at boot. When that workflow is deployed to a production pool through the dispatcher, the pool pods:

1. **Don't mount any workspace PVC.** They only get `comfyui-models` at `/models`.
2. **Only have nodes baked into the image.** At the time this was written, that was just ComfyUI-Manager.
3. **Don't run pip install at runtime.** Even if node files were present, Python deps would be missing.

Any workflow using custom nodes fails with `Unknown node type` errors in production.

### Architecture before this change

```
Dev Workspace Pod                     Production Pool Pod
├── /models (RWX: comfyui-models)     ├── /models (RWX: comfyui-models)
├── /workspace (RWX: workspace-xxx)   └── /app/custom_nodes/
│   ├── output/                           └── ComfyUI-Manager/  (only this)
│   ├── user/
│   └── custom_nodes/  ← user nodes
└── /app/custom_nodes/
    ├── ComfyUI-Manager/  (baked in)
    └── UserNode/ → /workspace/...  (symlinked at boot)
```

## Why This Is Harder Than Models

Models are inert binary blobs: mount them on a shared ReadWriteMany volume and you're done. Custom nodes are Python packages with:

- **Python dependencies** declared in `requirements.txt` (sometimes conflicting across nodes)
- **Native extensions**: some nodes compile C/CUDA code (SAM-2, insightface, dlib)
- **Install scripts**: `install.py` may download models, set up configs, or run arbitrary setup
- **Version coupling**: nodes depend on specific versions of torch, transformers, numpy, etc.

All nodes share a single Python environment. There are no per-node virtualenvs.

## Options Considered

### A. Bake All Nodes Into the Image

Add required custom nodes to `custom-nodes.txt` and install all deps at build time. Every production pod gets every node.

| | |
|---|---|
| **Pros** | Simple. Deterministic. No runtime dep installs. Tested via CI. Fast pod startup. |
| **Cons** | Larger image. Adding a node requires rebuild + rollout. Every pod pays the memory cost of every node. |

### B. Shared Volume for Nodes

Like models, mount a `comfyui-nodes` PVC and symlink at boot. Run `pip install` in an init container.

| | |
|---|---|
| **Pros** | Add nodes without rebuilding the image. |
| **Cons** | `pip install` at every pod startup is slow and non-deterministic. Network filesystems perform poorly for Python imports (many small .pyc files). Dep conflicts are invisible until boot. Mutating a shared volume can break running pods. |

### C. Per-Workflow Init Container

The dispatcher generates an init container that clones and installs only the nodes a workflow needs, derived from the workflow JSON.

| | |
|---|---|
| **Pros** | Each pool gets exactly the nodes it needs. |
| **Cons** | Slow startup (clone + pip per boot). Fragile (PyPI/GitHub availability). Needs a reverse map from ComfyUI node class names to git repos. |

### D. Pre-Built Node Bundles on Shared Storage

Build "node bundles" (code + pre-installed site-packages) on the shared volume via an Argo workflow. Add them to `PYTHONPATH` at boot.

| | |
|---|---|
| **Pros** | No pip at boot. Can version and roll back. |
| **Cons** | `PYTHONPATH` stacking causes subtle conflicts. Venvs on network storage are slow. Bundles need the same CUDA/torch base as the image. Complex to manage. |

### E. Curated Node Sets in Tagged Image Profiles

Maintain named profiles (e.g., `base`, `flux-production`), each with a defined node set. The dispatcher selects an image tag per workflow.

| | |
|---|---|
| **Pros** | Fully deterministic. CI-tested. Different pools can use different images. |
| **Cons** | Multiple image variants to maintain. The workflow-to-profile mapping needs configuration. |

## Chosen Approach: A, With a Path to E

**Bake a curated set of custom nodes into the image at build time, using `uv` for deterministic dependency resolution.**

### Rationale

- **Determinism wins for production inference.** Runtime `pip install` (options B, C, D) introduces failure modes that are invisible until a pod boots under load. Build-time failures are caught in CI.
- **Simplicity.** One image, one set of nodes, one resolved dependency tree. No init containers, no Python code on network storage, no PYTHONPATH hacks.
- **Proven at scale.** The [YanWenKun/ComfyUI-Docker](https://github.com/YanWenKun/ComfyUI-Docker) project bundles 50+ nodes with 300+ pre-resolved Python packages in a single image.
- **Popular nodes are well-behaved.** The most popular custom node packs (Impact Pack, WAS Suite, KJNodes, Essentials, ControlNet preprocessors, IPAdapter Plus, GGUF) have flexible dependency requirements and coexist without major conflicts.
- **Natural evolution to E.** If different workflow types later need different node sets (e.g., a FLUX profile vs. an SDXL profile), split `custom-nodes.txt` into named profiles and tag images accordingly. The Containerfile mechanics are identical; only the input file changes. The dispatcher already has a `COMFYUI_IMAGE` setting it passes to pool deployments.

### Why uv

The original Containerfile installed each node's `requirements.txt` sequentially with pip. Node B's install could silently downgrade a package that Node A needed, and conflicts were discovered at runtime.

**uv** (from Astral) replaces pip with:

- **Single-pass resolution**: pass all `requirements.txt` files at once. If two nodes need incompatible versions of `open_clip_torch`, the build fails immediately with a clear error.
- **Constraint support**: works with `constraints.txt` to protect torch versions.
- **`uv pip compile`**: produces a locked requirements file for fully reproducible builds.
- **10–100x faster** than pip for resolution and installation, which matters in a container build with many nodes.
- **`--override` flag**: works around bad upstream version bounds without forking nodes.

ComfyUI-Manager already has `use_uv` support, and `comfy-cli` ships a `--uv-compile` flag for the same batch-resolution approach.

## Implementation

### 1. The node list (`custom-nodes.txt`)

The design proposed a broad "golden set" (Impact Pack, Inspire Pack, WAS Suite, rgthree, IPAdapter Plus, AnimateDiff, VideoHelperSuite, UltimateSDUpscale and others). In practice the list grew only as deployed workflows needed nodes. As of this snapshot, `containers/comfyui/custom-nodes.txt` holds:

```
# --- Core ---
https://github.com/ltdrdata/ComfyUI-Manager.git
https://github.com/Fannovel16/comfyui_controlnet_aux.git
https://github.com/cubiq/ComfyUI_essentials.git
https://github.com/city96/ComfyUI-GGUF.git
https://github.com/1038lab/ComfyUI-RMBG.git
https://github.com/ty0x2333/ComfyUI-Dev-Utils.git
https://github.com/crystian/ComfyUI-Crystools.git
https://github.com/kijai/ComfyUI-Florence2.git
https://github.com/PozzettiAndrea/ComfyUI-DepthAnythingV3.git
https://github.com/zade23/ComfyUI-MoGe2.git
https://github.com/kijai/ComfyUI-KJNodes.git
https://github.com/scraed/LanPaint.git
```

Add or remove nodes based on the workflows you actually deploy. Several of these (Dev-Utils, Florence2, DepthAnythingV3, LanPaint) are not used by the example workflows and can be pruned. ComfyUI-Manager, ComfyUI-RMBG, ComfyUI-KJNodes and LanPaint are GPL-3.0, so a built image is a GPL-3.0 aggregate even though this repository only references them by URL.

### 2. Containerfile: clone, then resolve once with uv

```dockerfile
# --- Add uv ---
COPY --from=ghcr.io/astral-sh/uv:<version> /uv /usr/local/bin/uv

# --- Clone custom nodes (no pip install yet) ---
COPY custom-nodes.txt /tmp/custom-nodes.txt
RUN while IFS= read -r repo || [ -n "$repo" ]; do \
        repo=$(echo "$repo" | xargs); \
        [ -z "$repo" ] && continue; \
        [[ "$repo" == \#* ]] && continue; \
        node_name=$(basename "$repo" .git); \
        echo "Cloning custom node: $node_name"; \
        git clone --depth 1 "$repo" "/app/custom_nodes/$node_name"; \
    done < /tmp/custom-nodes.txt

# --- Install ALL node deps in one pass ---
COPY constraints.txt /app/constraints.txt
RUN --mount=type=cache,target=/root/.cache/uv \
    requirements=$(find /app/custom_nodes -name requirements.txt -printf "-r %p "); \
    if [ -n "$requirements" ]; then \
        uv pip install --system --no-cache-dir \
            --constraint /app/constraints.txt \
            $requirements; \
    fi
```

Key changes:
- The clone loop no longer runs `pip install` per node
- A single `uv pip install` resolves all node deps together
- `--constraint` pins torch and other trouble packages
- A cache mount speeds up rebuilds

### 3. `constraints.txt`

Pins for known-problematic packages (as built):

```
# Protect PyTorch CUDA builds
torch==2.10.0
torchvision==0.25.0
torchaudio==2.10.0

# Prevent numpy 1.x/2.x split issues
numpy>=2.0,<3

# Use headless opencv (avoids opencv-python vs opencv-contrib-python conflict)
opencv-python-headless>=4.10

# Keep transformers on 4.x unless explicitly needed
transformers>=4.50.3,<5

# Avoid protobuf conflicts (TensorFlow boundary)
protobuf>=4.25,<6
```

### 4. Run install.py scripts (built)

Some nodes need post-clone setup:

```dockerfile
RUN find /app/custom_nodes -maxdepth 2 -name install.py -exec python3 {} \;
```

Some `install.py` scripts download models. Models normally come from the shared volume, so audit these and skip or handle them selectively.

### 5. Not built: lockfile for reproducibility

Add a CI step (or justfile target) that compiles a lockfile:

```bash
find /app/custom_nodes -name requirements.txt > /tmp/req-files.txt
cat /tmp/req-files.txt | sed 's/^/-r /' | \
    xargs uv pip compile \
        --constraint constraints.txt \
        -o locked-requirements.txt
```

Commit the lockfile; the Containerfile then installs from it directly. Regenerate it when a node is added or updated. Pair this with pinning each node clone to a commit SHA, since today the clones take each repo's HEAD.

### 6. Not built: multi-stage build for native extensions

Some nodes (Impact Pack/SAM-2, insightface) need build tools. A builder stage keeps the runtime image free of gcc/cmake:

```dockerfile
FROM base AS builder
RUN apt-get update && apt-get install -y gcc g++ cmake
# ... compile native extensions ...

FROM base AS runtime
COPY --from=builder /usr/local/lib/python3.12/dist-packages /usr/local/lib/python3.12/dist-packages
```

None of the current nodes needed it.

## Future: Image Profiles (Option E)

If different workflow types need incompatible node sets, split without changing the build mechanics:

1. Create named node lists: `custom-nodes-base.txt`, `custom-nodes-flux.txt`, `custom-nodes-sdxl.txt`
2. Parameterize the Containerfile: `ARG NODE_PROFILE=base`
3. CI builds multiple images: `comfyui-platform:<tag>-base`, `comfyui-platform:<tag>-flux`
4. The dispatcher's `COMFYUI_IMAGE` setting already supports passing an image to pool deployments
5. Pool config gains an `image` or `nodeProfile` field

Start with one image and split only when forced by real conflicts.

## Risks and Mitigations

| Risk | Impact | Mitigation |
|------|--------|------------|
| Dependency conflict between nodes | Build fails | uv catches it at build time (not runtime). Remove the conflicting node or use `--override`. |
| Image size bloat | Slower pulls on new nodes | Use a multi-stage build. Monitor image size. Split into profiles if it grows past ~15GB. |
| Node update breaks existing workflows | Production regression | Pin node versions (commits or tags, not `--depth 1` of HEAD). Test in a dev workspace before updating the image. |
| `install.py` downloads models at build time | Image bloat, flaky builds | Audit install.py scripts. Skip model downloads (they come from shared storage). |
| Native compilation fails in CI | Build breaks | Add build deps to a builder stage. Cache compiled wheels. |
| Node abandoned or unmaintained | Security/compat risk | Curate the list actively. Prefer nodes from known maintainers. |

## Verification

1. **Build the image locally**: `just build-comfyui`, and verify uv resolves all deps without conflicts.
2. **Run locally**: start the container and confirm all custom nodes load (check ComfyUI startup logs for "loaded custom node" messages and the absence of import errors).
3. **Deploy to a dev workspace**: run a workflow that uses custom nodes.
4. **Deploy to a production pool**: submit the same workflow via the dispatcher API and verify it completes.
5. **Check image size**: compare before and after.
