# Design: Platform Service + LoRA Training

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. The platform service (REST + MCP), datasets, captioning and Argo-based training landed. Two parts changed after this design: the trainer uses diffusers, peft and accelerate as libraries through per-model adapters instead of ai-toolkit ([008](008-library-use-trainer-refactor.md)), and the LoRA registry is MLflow rather than JSON files in S3 ([011](011-lora-training-ux-v2.md)). MCP prompts were not built.

Depends on: [001-comfyui-platform.md](001-comfyui-platform.md), [002-dispatcher-architecture.md](002-dispatcher-architecture.md)

## Overview

Unify the ComfyUI platform behind a single service that powers both the web dashboard and an MCP server, and add LoRA training as a capability. The result: artists and developers can manage instances, workflows, training and deployment from the dashboard UI or from an MCP client such as Claude Desktop or Claude Code.

**Goals**:
- A single backend service powering the dashboard (REST) and AI assistants (MCP)
- Agents can discover, interact with, and orchestrate the full platform
- Artists can train LoRAs without a CLI or code
- Trained LoRAs land on the shared models volume and are instantly usable in ComfyUI

**Non-goals**:
- Replacing ComfyUI's own API (agents talk to ComfyUI directly for workflow operations)
- Full fine-tuning / DreamBooth (LoRA only)
- A public-facing API. The platform service has no authentication of its own; run it on a private network only.

Multi-GPU training was a non-goal here; it was added later via accelerate (1, 2, 4 or 8 GPUs per job).

## Architecture

```
┌──────────────────────────────────────────────────────────────────┐
│  Clients                                                         │
│                                                                  │
│  Dashboard (Vite)         MCP clients (Claude Desktop/Code, ...) │
│  ├─ Instances tab         ├─ MCP tools (platform ops)            │
│  ├─ Models tab            ├─ MCP resources (ComfyUI OpenAPI,     │
│  ├─ Datasets tab          │   platform guide)                    │
│  ├─ LoRA Training tab     └─ Direct HTTP to ComfyUI instance     │
│  ├─ Workflows tab                                                │
│  └─ MCP tab                                                      │
│         │                        │                               │
│         │  REST API              │  MCP (streamable HTTP)        │
│         └────────┬───────────────┘                               │
│                  ▼                                               │
│  ┌────────────────────────────────────────┐                      │
│  │  Platform Service (Go, :8090)          │                      │
│  │  ├─ REST API (/api/...)                │                      │
│  │  ├─ MCP Server (/mcp)                  │                      │
│  │  ├─ K8s client (instances, workspaces) │                      │
│  │  ├─ S3 client (datasets, outputs)      │                      │
│  │  ├─ Argo client (training jobs)        │                      │
│  │  └─ MLflow client (runs, registry)     │                      │
│  └──────────┬─────────────────────────────┘                      │
│             │                                                    │
│  ┌──────────▼────────────────────────────────────────────────┐   │
│  │  Kubernetes cluster                                       │   │
│  │                                                           │   │
│  │  ComfyUI Instances ──── agents talk directly (HTTP) ───┐  │   │
│  │  (dev, per-workspace)   /prompt, /view, /models, etc.  │  │   │
│  │                                                        │  │   │
│  │  Dispatcher + pools     (production workflows)         │  │   │
│  │                                                        │  │   │
│  │  Argo Workflows         (LoRA training jobs)           │  │   │
│  │  ┌───────────┐ ┌──────────────┐ ┌──────────────┐      │  │   │
│  │  │ Caption   │→│ LoRA train   │→│ Register     │      │  │   │
│  │  │ (JoyCapt) │ │ (diffusers)  │ │ (MLflow)     │      │  │   │
│  │  └───────────┘ └──────────────┘ └──────────────┘      │  │   │
│  │                                                        │  │   │
│  │  RWX volume: comfyui-models/   S3: training datasets   │  │   │
│  │  MLflow: experiments + models  Argo: workflow engine   │  │   │
│  └────────────────────────────────────────────────────────┘  │   │
└──────────────────────────────────────────────────────────────────┘
```

### Key Architectural Decision: MCP ≠ API Proxy

The MCP server does **not** replicate ComfyUI's API surface as tools. Instead:

1. **MCP tools** handle platform operations that need K8s, S3, Argo, or GitOps: things an agent can't do with plain HTTP.
2. **MCP resources** give the agent the ComfyUI OpenAPI description and a platform guide, so it knows *how* to talk to ComfyUI directly.
3. **The agent calls ComfyUI directly** over HTTP for workflow development: submitting prompts, fetching outputs, listing models, browsing nodes.

This avoids a leaky abstraction. ComfyUI's API is rich and well suited to direct use. The MCP server adds value where the agent *can't* act alone: managing K8s resources, submitting Argo workflows, handling S3 datasets.

## Platform Service

The platform service replaced an earlier standalone dashboard backend (a single Go service plus a Vite frontend), absorbing it in one move. The REST API for instances and workspaces stayed identical, so the frontend didn't need changes for existing features.

### REST API

Consumed by the dashboard frontend. As built:

**Instances & Workspaces**:
- `GET/POST /api/workspaces`, `DELETE /api/workspaces/{name}`
- `GET /api/instances`, `POST /api/instances/{workspace}/start`, `POST /api/instances/{workspace}/stop`, `DELETE /api/instances/{workspace}`
- `GET /api/nodes/gpu-summary`

**Dispatcher** (see [005](005-dispatcher-playground-ui.md)):
- `GET /api/endpoints`, `GET /api/dispatcher/pools`, `GET /api/dispatcher/workflow/{name}/meta`
- `POST /api/dispatcher/generate`, `POST /api/dispatcher/edit`, `GET /api/dispatcher/output/{name}/{filename...}`
- `POST /api/input-images/upload`, `GET /api/input-images`

**Datasets**:
- `POST /api/datasets`, `GET /api/datasets`, `GET /api/datasets/{id}`, `DELETE /api/datasets/{id}`
- `POST /api/datasets/{id}/upload-urls`: presigned S3 PUT URLs
- `POST /api/datasets/{id}/caption`: trigger auto-captioning
- `PUT /api/datasets/{id}/images/{image}/caption`: update a caption

**Training**:
- `GET /api/training/presets`
- `POST /api/training/jobs`, `GET /api/training/jobs`, `GET /api/training/jobs/{id}`
- `GET /api/training/jobs/{id}/metrics`, `GET /api/training/jobs/{id}/checkpoints`
- `POST /api/training/jobs/{id}/cancel`

**LoRAs**:
- `GET /api/loras`, `GET /api/loras/{id}`, `POST /api/loras/upload`, `POST /api/loras/promote`
- `GET /api/mlflow/artifacts`

**Models**:
- `GET /api/models` (base models on the shared volume), `GET /api/models/all`
- `POST /api/models/downloads`, `GET /api/models/downloads`, `GET /api/models/downloads/{id}`, `POST /api/models/downloads/{id}/cancel`

### MCP Server

#### Tools (Platform Operations)

Actions that need K8s, S3, Argo, or other infrastructure access. As built there are 27:

```
Instances & workspaces:  list_instances, start_instance, stop_instance,
                         list_workspaces, create_workspace
GPU status:              gpu_summary
Datasets:                list_datasets, create_dataset, get_upload_urls,
                         update_caption, auto_caption
Training:                start_training, training_status, list_training_jobs,
                         training_metrics, training_logs
LoRAs:                   list_loras
Models:                  list_all_models, download_model, download_status
Dispatcher:              list_endpoints, list_pools, pool_advisor,
                         list_production_workflows, generate_image
Deployment:              deploy_workflow, deploy_workflow_status
```

#### Resources (Knowledge for the Agent)

**`comfyui://guide`**: a platform guide (similar to a Claude Code skill), rendered at request time from `platform-service/resources/platform-guide.md` with live data (base models, running instances, GPU summary, deployed endpoints, LoRAs). It teaches:
- How the platform works end to end (instances, workflows, dispatcher, training)
- The workflow development loop: start instance → create workflow → test → iterate → deploy
- How to talk to ComfyUI's API (key endpoints, workflow JSON format, `/object_info`)
- How LoRA training works (dataset prep → caption → train → use)
- Common patterns: txt2img, img2img, LoRA loading, ControlNet, upscaling

**`comfyui://openapi`**: an unofficial, hand-written OpenAPI 3.1 description of the ComfyUI HTTP API, covering:
- `POST /prompt`, `GET /history/{prompt_id}`, `GET /view`
- `GET /object_info`, `GET /models`, `GET /models/{folder}`
- `POST /upload/image`, `GET /system_stats`, `GET /queue`, `POST /interrupt`

**`comfyui://instance/{workspace}`**: a dynamic resource returning the instance URL, status, and a pointer to the OpenAPI resource. This is the entry point an agent uses to "connect" to an instance.

#### Prompts (not built)

Pre-built prompt templates for common tasks were planned: `develop-workflow` (guide the agent through the full loop) and `train-lora` (dataset prep, training, verification).

### MCP Transport

**Streamable HTTP** at `/mcp` on the platform service (the design originally said SSE). Reach it over a private network such as a tailnet or a port-forward.

MCP client configuration:
```json
{
  "mcpServers": {
    "comfyui-platform": {
      "url": "http://comfyui-platform:8090/mcp"
    }
  }
}
```

No local binary is needed.

### How an Agent Develops a Workflow

```
1. Agent reads comfyui://guide           → understands the platform
2. Agent calls list_instances             → sees the "alice" workspace is stopped
3. Agent calls start_instance("alice")    → instance starts, returns URL
4. Agent reads comfyui://openapi          → knows ComfyUI's API
5. Agent calls GET {url}/object_info      → discovers available nodes
6. Agent calls GET {url}/models/diffusion_models → finds Qwen-Image
7. Agent constructs a workflow JSON       → using node types from object_info
8. Agent calls POST {url}/prompt          → submits workflow
9. Agent polls GET {url}/history/{id}     → waits for completion
10. Agent calls GET {url}/view?filename=  → retrieves output image
11. Agent evaluates the result, modifies the workflow, repeats 7-10
12. Agent calls deploy_workflow           → commits it for the dispatcher
```

Steps 1-3 and 12 use MCP. Steps 4-11 are direct HTTP to ComfyUI. The MCP server enables the workflow but doesn't mediate every call.

In this release step 12 is opt-in: `deploy_workflow` is offered only when the operator sets `ENABLE_DEPLOY_WORKFLOW=true`, and otherwise the agent hands the files to a person to commit. See "What to do instead" under Deployment Flow in [004](004-next-gen-dispatcher.md).

### Deployment

The manifests live in `gitops/platform/service/`. In outline:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: comfyui-platform
  namespace: comfyui
spec:
  replicas: 1
  template:
    spec:
      containers:
      - name: platform
        image: ghcr.io/your-org/comfyui-platform-service:<tag>
        ports:
        - containerPort: 8090
        env:
        - name: S3_BUCKET
          value: "your-bucket-datasets"
        - name: ARGO_NAMESPACE
          value: "comfyui"
        - name: MLFLOW_TRACKING_URI
          value: "http://mlflow:5000"
        - name: DISPATCHER_URL
          value: "http://comfyui-dispatcher:80"
        - name: EXTERNAL_API_URL
          value: "https://comfyui.example.com"
        volumeMounts:
        - name: models
          mountPath: /models
      nodeSelector:
        kubernetes.io/arch: amd64
```

RBAC: a ServiceAccount with permissions for Deployments, PVCs and Services in the `comfyui` namespace, plus Argo Workflow submission. See `docs/deploying.md` for every setting.

## ComfyUI OpenAPI Description

ComfyUI doesn't publish an OpenAPI spec, so the platform carries a hand-written, unofficial one (`platform-service/resources/comfyui-openapi.yaml`), served as an MCP resource. The authoritative API is upstream ComfyUI's.

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/prompt` | POST | Submit workflow JSON for execution |
| `/prompt` | GET | Current queue info |
| `/queue` | GET | Running and pending items |
| `/history/{prompt_id}` | GET | Execution results with output filenames |
| `/view` | GET | Retrieve output/input/temp images |
| `/object_info` | GET | Full node class library (types, inputs, outputs, defaults) |
| `/object_info/{class}` | GET | Single node class info |
| `/models` | GET | List model folder names |
| `/models/{folder}` | GET | List files in a model folder |
| `/upload/image` | POST | Upload an input image |
| `/system_stats` | GET | GPU/VRAM/system info |
| `/interrupt` | POST | Cancel current execution |
| `/free` | POST | Unload models from VRAM |
| `/embeddings` | GET | List embeddings |

It was written against ComfyUI v0.16.3; the image now pins a newer release, so check it when you upgrade.

## Dataset Management

### Upload Flow

1. The artist creates a dataset in the UI (name, type: Character/Style/Object, trigger word)
2. The artist drags images into the upload area
3. The frontend requests presigned S3 PUT URLs from the platform service
4. The browser uploads directly to S3 (no traffic through the service)
5. The platform service tracks uploaded image keys in metadata

### S3 Layout

```
s3://your-bucket-datasets/
  datasets/{dataset-id}/
    images/              # Uploaded training images
    captions/            # Auto-generated + edited captions (.txt)
    metadata.json        # name, type, trigger_word, created_at, status
  outputs/{lora-name}/
    checkpoints/         # Intermediate checkpoints
    final/               # Final .safetensors file
    samples/             # Sample images generated during training
```

Suggested lifecycle policy: delete intermediate checkpoints after 7 days.

### Auto-Captioning

Captioning runs as the first step of the Argo training workflow, on the same GPU that will do the training. This avoids provisioning a separate GPU for a two-minute captioning job: caption → train → register, one GPU provision for the whole pipeline.

To preview captions before committing to training, submit a caption-only workflow. The dashboard offers both paths:
- **"Auto-Caption + Train"**: captions are generated, then training begins immediately
- **"Auto-Caption Only"**: generates captions for review; training runs later with `skip-caption=true`

The captioning step runs **JoyCaption** against uploaded images and writes `.txt` sidecar files back to S3. Caption mode varies by dataset type:
- **Character**: omit physical descriptions (the trigger word encodes appearance)
- **Style**: focus on artistic qualities, medium, technique
- **Object**: describe the object in context, mention the trigger word

### Why JoyCaption

- Purpose-built for diffusion model training data
- Natural language captions (preferred for Flux- and Qwen-family LoRA training)
- Supports custom instructions per caption mode
- Widely recommended in LoRA training guides

JoyCaption's weights declare no license of their own and are built on Llama 3.1, so they likely inherit the Llama 3.1 Community License. Deployers decide whether to use it; bringing your own captions works too.

### Metadata Store

S3 only (`metadata.json` per dataset). Move to a database if query patterns demand it.

## Training Pipeline

### Argo WorkflowTemplate

The template lives in `gitops/platform/training/workflow-template.yaml`, with `-2gpu`, `-4gpu` and `-8gpu` variants (Argo can't parameterize resource requests, hence four templates). In outline:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: lora-training
  namespace: comfyui
spec:
  entrypoint: train
  serviceAccountName: lora-training
  arguments:
    parameters:
    - name: dataset-id
    - name: base-model
    - name: trigger-word
    - name: lora-name
    - name: training-type
    - name: steps
    - name: learning-rate
    - name: lora-rank
    - name: resolution
    - name: skip-caption
    - name: sample-prompts
    - name: sample-interval
    - name: mlflow-experiment
  templates:
  - name: train
    steps:
    - - name: caption
        template: auto-caption
        when: "{{workflow.parameters.skip-caption}} != true"
    - - name: train-lora
        template: train-lora
    - - name: register
        template: register-lora

  - name: auto-caption
    metadata:
      labels:
        kai.scheduler/queue: standard
    container:
      image: ghcr.io/your-org/comfyui-lora-trainer:<tag>
      command: [python3, caption.py]
      # args: dataset S3 URI, mode, trigger word
    schedulerName: kai-scheduler
    priorityClassName: standard

  - name: train-lora
    metadata:
      labels:
        kai.scheduler/queue: standard
    container:
      image: ghcr.io/your-org/comfyui-lora-trainer:<tag>
      command: [python3, run_training.py]
      # args: dataset S3 URI, base model, trigger word, steps, lr, rank, resolution
      # env: MLFLOW_TRACKING_URI, MLFLOW_EXPERIMENT_NAME, HF_TOKEN, NUM_GPUS
    schedulerName: kai-scheduler
    priorityClassName: standard

  - name: register-lora
    container:
      image: ghcr.io/your-org/comfyui-lora-trainer:<tag>
      command: [python3, register.py]
      # copies the final LoRA to /models/loras/ and registers it in MLflow
```

The KAI scheduler fields (queue label, `schedulerName`, `priorityClassName`) are specific to the reference cluster; on a cluster with the default scheduler, remove them in an overlay.

### Training Presets

As built (`platform-service/internal/service/training.go`):

| Preset | Family | Steps | LR | Rank | Resolution |
|--------|--------|-------|----|------|------------|
| **Character (quick)** | Flux | 1000 | 1e-4 | 16 | 1024 |
| **Character (quality)** | Flux | 2500 | 5e-5 | 32 | 1024 |
| **Style** | Flux | 2000 | 1e-4 | 16 | 1024 |
| **Object** | Flux | 1500 | 1e-4 | 16 | 1024 |
| **Qwen Style** | Qwen-Image | 2500 | 1e-4 | 16 | 1024 |
| **Qwen Character** | Qwen-Image | 2000 | 5e-5 | 32 | 1024 |
| **Custom** | any | user | user | user | user |

Artists pick a preset; advanced users expand a panel to tune parameters. FLUX.1-dev weights are under a non-commercial license, so the Flux presets assume you hold a suitable license; Qwen-Image is Apache-2.0.

### MLflow Integration

The trainer logs to MLflow:
- Parameters: base model, dataset, steps, LR, rank, type
- Metrics: loss per step
- Artifacts: the final `.safetensors`, sample images

The platform service reads MLflow to display progress and results, and (after [011](011-lora-training-ux-v2.md)) uses the MLflow model registry as the LoRA registry. The [MLflow guide](../guides/mlflow.md) covers the details.

## Training Tool

### Original choice: ai-toolkit (superseded)

The first trainer wrapped ostris's ai-toolkit: Flux-first, YAML-configured, simple defaults. Alternatives considered at the time:

- **kohya_ss / sd-scripts**: the industry standard with the broadest model support, but complex configuration that is harder to automate reliably.
- **SimpleTuner**: S3-native dataset loading and many model families, with a smaller community and a steeper learning curve.
- **OneTrainer**: a polished GUI with broad model support, less suited to headless Kubernetes.
- **FluxGym**: a dead-simple UX built on kohya, local-GPU only; a good UX reference rather than a backend.

### As built: diffusers as a library

The trainer was rewritten to use diffusers, peft and accelerate as libraries, behind a small `ModelAdapter` interface with adapters for Flux and Qwen-Image (`containers/trainer/trainer/adapters/`). It precaches VAE latents and text-encoder outputs so large models fit, supports multi-GPU through accelerate, and saves resumable checkpoints. See [007](007-diffusers-training-backend.md) and [008](008-library-use-trainer-refactor.md).

### Advanced techniques (future)

- **LoRA+**: different learning rates for the A/B matrices
- **DoRA**: weight-decomposed LoRA
- **T-LoRA**: timestep-dependent rank adaptation (research stage)

## Containers

1. **Platform service** (`comfyui-platform-service`): a Go binary serving the REST API, the MCP server and the built dashboard. CPU-only.
2. **Trainer** (`comfyui-lora-trainer`): one image for captioning, training and registration (sequential Argo steps on the same GPU). CUDA 12.9 + PyTorch, JoyCaption, diffusers/peft/accelerate, the MLflow client, S3 access for datasets and outputs, and the shared models volume for base models and the final LoRA. One image avoids maintaining near-identical CUDA/PyTorch containers; the Argo workflow selects the entrypoint (`caption.py`, `run_training.py`, `register.py`).
3. **Model downloader** (`comfyui-model-downloader`): fetches models from Hugging Face, CivitAI or a URL onto the shared volume.

All are built via the `justfile`.

## GPU Scheduling

The reference cluster runs the **NVIDIA KAI Scheduler** with a hierarchical queue system. It is cluster infrastructure: the platform service submits workloads with the right labels and lets KAI handle scheduling, preemption and fairness. On a cluster without KAI, use the default scheduler with PriorityClasses (or Kueue/Volcano) and strip the KAI fields.

### Queue Placement

Training and captioning jobs run on the `standard` queue and priority class, below the `critical` class used by production pools. The original design used a dedicated preemptible `training` queue that borrows surplus capacity, protected by a minimum runtime (`preemptMinRuntime`) so long jobs aren't preempted late.

### GPU Provisioning

When a training job is submitted:

1. The platform service submits an Argo Workflow with the scheduler labels
2. The scheduler evaluates queue capacity and schedules immediately if GPUs are free
3. If no GPUs are available, the pod goes Pending and the cluster autoscaler provisions a GPU node (minutes)
4. If all GPUs are held by higher-priority workloads, the job waits in the queue
5. Training runs (typically tens of minutes for one LoRA)
6. On completion the GPU is released

### Preemption Handling

If a training job is preempted:

- The trainer saves resumable checkpoints (accelerate state plus LoRA weights) at intervals
- Argo retries the step
- Training resumes from the last checkpoint on a new node

## Repo Structure

```
platform-service/
  cmd/server/main.go              # HTTP + MCP server entrypoint
  internal/
    handlers/                     # REST route handlers
    mcp/server.go                 # MCP server setup
    mcp/tools.go                  # MCP tool implementations
    mcp/resources.go              # MCP resource handlers
    service/                      # instances, workspaces, datasets, training, LoRAs, models
    k8s/                          # K8s operations
    s3/client.go                  # S3 operations
    argo/client.go                # Argo Workflow submission
    mlflow/client.go              # MLflow queries
  resources/
    comfyui-openapi.yaml          # unofficial OpenAPI 3.1 description of ComfyUI
    platform-guide.md             # platform guide template for agents
  ui/                             # Vite frontend
  Containerfile
containers/
  trainer/                        # caption.py, run_training.py, register.py, trainer/
  downloader/
gitops/
  platform/service/               # platform service manifests
  platform/training/              # WorkflowTemplates
```

## Decisions

1. **Captioning timing.** Captioning runs as the first step of the training workflow, on the same GPU. Artists can also run caption-only to review before training.

2. **GPU scheduling.** Training and captioning run below production pools in priority and can be preempted by them. The scheduler is cluster infrastructure, not part of this platform.

3. **Checkpoint resume on preemption.** The trainer writes resumable checkpoints; Argo retries the step on preemption.

4. **ComfyUI OpenAPI description.** Hand-written and pinned to a ComfyUI version, updated manually on upgrade. The HTTP surface is stable and changes infrequently.

5. **Base model discovery.** Auto-detected from the shared volume's model folders. The platform service exposes whatever is there; whether a model suits LoRA training is the user's call.

6. **Dataset size limits.** A hard cap of 500 images per dataset, enforced when issuing presigned upload URLs.

7. **Platform guide.** Dynamic, not static. The base template lives in the repo as markdown; the service fills in live sections (models, instances, endpoints, GPU capacity, LoRAs) before serving it as an MCP resource.

8. **Dashboard migration strategy.** Big-bang: the earlier dashboard was absorbed into the platform service in a single move rather than run side by side.
