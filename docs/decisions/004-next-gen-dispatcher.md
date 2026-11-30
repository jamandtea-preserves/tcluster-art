# Design: Next-Generation Dispatcher

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Fingerprinting, five pool policies, dispatcher-owned pool Deployments, per-pod queue-depth routing, an EndpointSlice watcher, the OpenAI adapter and Prometheus metrics all landed. VRAM is declared per workflow rather than estimated, and autoscaling (KEDA) was not built: replicas are static per pool class.
> **At the snapshot no pools were running.** On 2026-06-18 the production pool policy was set to `none`, the dispatcher deleted every pool Deployment and the GPU nodes drained (d3d8889). Where this record says pools run, read it as the state before that date.

Supersedes: [002-dispatcher-architecture.md](002-dispatcher-architecture.md). Subsumes: [003-openai-image-api-adapter.md](003-openai-image-api-adapter.md).

## Overview

Evolve the dispatcher from a static proxy into a model-aware router that manages multiple ComfyUI pools and adapts external API interfaces.

The first dispatcher (002) was a lightweight Go service that loaded workflow JSONs, merged user inputs, and forwarded to a single undifferentiated ComfyUI pool. This design adds five capabilities:

1. **Workflow intelligence**: static analysis of workflow JSON to extract model dependencies
2. **Pool policies**: grouping workflows into model-affinity pools under configurable strategies
3. **Pool lifecycle management**: the dispatcher creates and manages its own pool Deployments and Services via client-go
4. **Interface adaptation**: OpenAI-compatible endpoints alongside the native API
5. **Observability**: per-pool and per-workflow metrics for scaling and monitoring

## Background: How ComfyUI Uses GPUs

The dispatcher design follows from ComfyUI's model caching behavior:

- **Base checkpoints** (SDXL, Flux, Qwen-Image, etc.) are loaded lazily into VRAM on first use and cached. Loading is slow (10-30s or more). Once loaded, subsequent requests reuse the cached model with no reload cost.
- **LoRAs** are small (100-400MB) and applied dynamically on top of the cached base model at inference time. Switching LoRAs between requests does **not** reload the base model.
- **Secondary models** (ControlNet, IP-Adapter, VAE, text encoders) are loaded as separate objects. Multiple secondary models pile up VRAM usage.
- **Eviction** is LRU. If two workflows use different base checkpoints and alternate on the same pod, every request pays the full load cost. This is the primary latency enemy.
- **Execution** is serial: one prompt at a time per ComfyUI process. No batching across requests.

**Key insight**: the pool key is the base checkpoint. Workflows sharing a base checkpoint (even with different LoRAs) can efficiently share a pool. Workflows with different base checkpoints should be on separate pools to avoid cache thrashing.

## Architecture

```
                    External Clients
                          │
                    ┌─────▼──────────────────────────────────┐
                    │            Dispatcher (:8080)           │
                    │                                        │
                    │  ┌──────────────────────────────────┐  │
                    │  │  Interface Adapters               │  │
                    │  │  /v1/images/generations (OpenAI)  │  │
                    │  │  /v1/images/edits (OpenAI)        │  │
                    │  │  /v1/models (OpenAI)              │  │
                    │  │  /v1/jobs (async, optional)       │  │
                    │  │  /workflows/{name}/... (native)   │  │
                    │  └──────────────┬───────────────────┘  │
                    │                 │                       │
                    │  ┌──────────────▼───────────────────┐  │
                    │  │  Workflow Intelligence            │  │
                    │  │  - Fingerprinting (model deps)   │  │
                    │  │  - Pool assignment               │  │
                    │  │  - Declared VRAM                 │  │
                    │  └──────────────┬───────────────────┘  │
                    │                 │                       │
                    │  ┌──────────────▼───────────────────┐  │
                    │  │  Pool Router                     │  │
                    │  │  workflow → pool → pod            │  │
                    │  │  queue-depth-aware routing       │  │
                    │  └──────────────┬───────────────────┘  │
                    │                 │                       │
                    │  ┌──────────────▼───────────────────┐  │
                    │  │  Pool Lifecycle + API             │  │
                    │  │  K8s reconciliation (client-go)  │  │
                    │  │  /pool-advisor  /pools  /metrics │  │
                    │  └─────────────────────────────────┘  │
                    └─────────────┬──────────────────────────┘
                                  │
              ┌───────────────────┼───────────────────┐
              ▼                   ▼                   ▼
     ┌─────────────────┐ ┌─────────────────┐ ┌──────────────┐
     │ Pool: qwen-image │ │ Pool: klein-4b  │ │ Pool: ...    │
     │ K8s Service      │ │ K8s Service     │ │ K8s Service  │
     │ ┌───┐ ┌───┐     │ │ ┌───┐           │ │              │
     │ │pod│ │pod│ ... │ │ │pod│ ...       │ │              │
     │ └───┘ └───┘     │ │ └───┘           │ │              │
     └─────────────────┘ └─────────────────┘ └──────────────┘
```

## Layer 1: Workflow Intelligence

### Fingerprinting

At startup (and when workflows change), the dispatcher walks each workflow JSON and extracts the model dependency graph by `class_type` (`internal/fingerprint/fingerprint.go`):

| class_type | What it loads | Role in pooling |
|---|---|---|
| `CheckpointLoaderSimple` | Base checkpoint | **Pool key**: primary |
| `UNETLoader` | Diffusion model (Flux/Qwen-style) | **Pool key**: primary |
| `UnetLoaderGGUF` | Quantized diffusion model (ComfyUI-GGUF) | **Pool key**: primary |
| `CLIPLoader` | Text encoder | Secondary (VRAM additive) |
| `VAELoader` | VAE | Secondary |
| `ControlNetLoader` | ControlNet | Secondary (VRAM additive) |
| `IPAdapterModelLoader` | IP-Adapter | Secondary (VRAM additive) |
| `LoraLoader`, `LoraLoaderModelOnly` | LoRA | **Transparent**: ignored for pooling |
| `UpscaleModelLoader` | Upscaler (ESRGAN etc.) | Secondary |

A workflow whose primary loader isn't recognised gets an empty checkpoint and lands in an `unknown` pool, so add new loader classes to the table when you adopt them.

The result is a **workflow manifest** per workflow:

```json
{
  "workflow": "t2i-qwen-style",
  "checkpoint": "qwen_image_2512_fp8_e4m3fn_scaled_comfyui.safetensors",
  "secondary_models": ["qwen_image_vae.safetensors", "qwen_2.5_vl_7b_fp8_scaled.safetensors"],
  "loras": ["mystyle-v1.safetensors"],
  "peak_vram_mib": 32256,
  "pool": "qwen-image-2512-fp8-cri"
}
```

### VRAM: declared, not estimated

The original design estimated VRAM from model file sizes on the shared volume. That proved too approximate (precision, activations, resolution and LoRA patching all matter), so as built the operator **declares** peak VRAM per workflow in `.meta.json`:

```json
{
  "resources": {
    "peak_vram_mib": 32256,
    "peak_vram_source": "measured",
    "pool_class": "critical"
  }
}
```

The value should come from a measured peak (e.g., DCGM framebuffer-used during a representative run) plus headroom. `pool.checkpointOverrides` in `pool-config.yaml` can raise the floor for every pool using a given checkpoint. Workflows without a declaration are rejected unless `DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB` provides a fallback. See [017-pool-strategy-improvements.md](017-pool-strategy-improvements.md) for the headroom lessons.

The declared peak drives placement: pool pods get a required node affinity on the GPU Operator's `nvidia.com/gpu.memory` label, as a range from `peak-1` to `peak×2`, so a small pool can't squat on the only large GPU.

In practice the declared value did a second job, and it was a bit of a hack. Because it sets the affinity range, it was sometimes set to steer a pool onto a particular GPU type rather than to match what the workflow needed. On 2026-04-17, when the H100 capacity ended, the bf16 values were lowered to 46,000 MiB so the pool would fit on 46,068 MiB L40S cards (f6ca782, repeated in the source files in 9cb48f1); on 2026-04-29 they were raised to 47,104 to exclude L40S and force H100 (e26d8cd), then to 49,408 so the range covered both the 96 GB RTX PRO 6000 and H100 but not L40S or A100 (0afa027). The fp8 values went to 41,216 to exclude A100-40GB after OOMs (37b38ea), and then to 49,408 so both pools landed on the 96 GB cards (c4b156f). That last change is a consequence of the upper bound: with the measured fp8 peak of 32,256 MiB, `peak×2` (64,512) is below the 97,887 MiB the 96 GB card reports, so the pool could not be scheduled there until the declared value was raised. Other changes in the same period corrected or replaced values (139713e, 167863e, 57ea52c, fa730b0, 9236a2c). A declared value is therefore not always a measured need; read the workflow's `peak_vram_notes`, and see the [GPU fleet migration write-up](rca-2026-04-29-gpu-fleet-migration.md).

## Layer 2: Pool Policies

### How Policies Work

A pool policy is a strategy for grouping workflows into pools. The dispatcher computes the pool layout for every policy deterministically from the fingerprinting results (`internal/pool/policy.go`). As built there are five:

- **`single`**: all workflows go to one pool, sized for the largest VRAM need.
- **`optimized`**: one pool per distinct base checkpoint × pool class. Zero cross-model eviction.
- **`per-workflow`**: one pool per workflow. Useful for isolation and debugging.
- **`manual`**: workflows are placed in the pool named by `resources.pool` in their `.meta.json`; unassigned workflows go to a fallback pool.
- **`none`**: no pools. The dispatcher tears down all pool resources but keeps serving its API (prompt requests return 503).

All policies are always computed and exposed via the advisor API, so an operator can see what each would look like for the current workflow set. One policy is active at a time.

### Pool Advisor API

```
GET /pool-advisor
```

Returns pool layouts computed under each policy (abbreviated):

```json
{
  "active_policy": "optimized",
  "workflows": [
    { "name": "t2i-qwen", "checkpoint": "qwen_image_2512_fp8_e4m3fn_scaled_comfyui.safetensors", "peak_vram_mib": 32256 },
    { "name": "t2i-small", "checkpoint": "flux-2-klein-4b.safetensors", "peak_vram_mib": 16384 }
  ],
  "policies": {
    "single": {
      "pools": [
        { "name": "default", "workflows": ["t2i-qwen", "t2i-small"], "peak_vram_mib": 32256 }
      ]
    },
    "optimized": {
      "pools": [
        { "name": "qwen-image-2512-fp8-cri", "workflows": ["t2i-qwen"], "peak_vram_mib": 32256 },
        { "name": "flux-2-klein-4b-std", "workflows": ["t2i-small"], "peak_vram_mib": 16384 }
      ]
    }
  }
}
```

No "tradeoffs" prose: the data speaks for itself. An operator sees that `single` gives one large-GPU pool and `optimized` gives two pools on right-sized GPUs.

### From Policy to Kubernetes

The dispatcher manages its own pool infrastructure directly via the K8s API. This makes it self-contained: it can be deployed in a cluster without the platform service.

**Operator configuration** is a single YAML file in gitops (`gitops/production/pool-config.yaml`, mounted as a ConfigMap):

```yaml
policy: optimized    # optimized | single | per-workflow | manual | none
minReplicas: 1
maxReplicas: 3
poolClassDefaults:
  critical: { replicas: 1 }
  standard: { replicas: 1 }
warmupOverrides:
  qwen_image_2512_fp8_e4m3fn_scaled_comfyui.safetensors: { workflow: t2i-qwen }
checkpointOverrides: {}
```

The operator commits this file, the GitOps tool (ArgoCD in the reference setup) syncs the ConfigMap, and the dispatcher does the rest:

1. Operator commits `pool-config.yaml` with the desired policy and replica settings
2. GitOps syncs the ConfigMap into the cluster
3. Dispatcher detects the change (fsnotify hot reload with debounce)
4. Dispatcher computes pools from fingerprinting + the active policy
5. Dispatcher reconciles K8s resources: creates/updates/deletes a Deployment and a headless Service per pool, with labels, scheduler settings, VRAM-range node affinity and a readiness probe
6. The scheduler (KAI in the reference cluster, or the default scheduler) and the cluster autoscaler provision GPU nodes
7. Pods start, pass readiness, and the dispatcher runs a warmup prompt on each new pod
8. Dispatcher discovers ready pods and begins routing

**Changing policies** is the same: update `pool-config.yaml`, commit, push. The dispatcher reconciles, tearing down old pools and creating new ones.

The dispatcher needs K8s RBAC scoped to pool resources only:
- Deployments and Services in its namespace carrying `comfyui.jamandtea.net/managed-by: dispatcher`
- Read access to EndpointSlices for pod discovery

The `managed-by` label ensures the dispatcher only touches resources it created. Dev instances, training workflows and platform-service resources are untouched.

**Advisory path**: before committing, operators can query `GET /pool-advisor` to preview what each policy would produce.

## Layer 3: Pool Lifecycle Management

The dispatcher manages pool K8s resources using client-go (`internal/k8s/`).

### Pool Labels

Each pool's pods carry labels that glue together routing, scaling and scheduling:

```yaml
metadata:
  labels:
    comfyui.jamandtea.net/managed-by: dispatcher
    comfyui.jamandtea.net/pool: qwen-image-2512-fp8-cri
    comfyui.jamandtea.net/checkpoint: qwen-image-2512-fp8
    kai.scheduler/queue: critical
spec:
  schedulerName: kai-scheduler
  priorityClassName: critical
```

The `managed-by: dispatcher` label scopes the dispatcher's RBAC. The queue label, scheduler name and priority class are for the KAI scheduler; on a cluster without KAI they must be switched off.

### Headless Services

Each pool gets a headless Service (`clusterIP: None`) selecting on the pool label:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: cfy-qwen-image-2512-fp8-cri
  labels:
    comfyui.jamandtea.net/managed-by: dispatcher
spec:
  clusterIP: None
  selector:
    comfyui.jamandtea.net/pool: qwen-image-2512-fp8-cri
  ports:
    - port: 8188
      targetPort: 8188
```

Headless Services return individual pod IPs via DNS, so the dispatcher can do queue-depth-aware routing by querying each pod's ComfyUI `/queue` endpoint directly. This is the standard K8s pattern for client-side load balancing. No service mesh required.

### Reconciliation

On startup and whenever workflows or `pool-config.yaml` change, the dispatcher reconciles:

1. Compute desired pools from fingerprinting + active policy + replica config
2. List existing pool Deployments (by the `managed-by: dispatcher` label)
3. Create pools that should exist but don't
4. Update pools whose spec has drifted
5. Delete pools that no longer have any workflows assigned

The original design reconciled only on input changes. As built, it also runs a periodic drift check (`RECONCILE_INTERVAL`), so hand edits or deleted resources are repaired.

Single-GPU pools use the `Recreate` strategy rather than `RollingUpdate`: with one replica and only one feasible node, a rolling update deadlocks waiting for a second GPU that doesn't exist.

### Pod Warmup

New pool pods must load their base checkpoint before taking real traffic:

- The readiness probe uses ComfyUI's `/system_stats` endpoint
- When a new pod becomes ready, the dispatcher submits a warmup prompt for one of the pool's workflows, chosen by `warmupOverrides` (keyed by checkpoint) or the pool-class default, falling back to the first workflow alphabetically
- A `<workflow>.warmup.json` file next to the workflow can supply asset-free inputs for the warmup prompt
- Warmup outcomes are counted in `dispatcher_warmup_total`

See [rca-2026-04-23-warmup-and-routing.md](rca-2026-04-23-warmup-and-routing.md) for why warmup must be asset-free and must report failure.

## Layer 4: Interface Adaptation

### Native API

```
POST /workflows/{name}/prompt       queue a prompt (async, or sync with ?wait=true)
GET  /workflows/{name}/history/{id} check prompt status
GET  /workflows/{name}/output/{file} retrieve generated output (pinned to the producing pod)
POST /workflows/{name}/upload       upload an input image to a pool pod
GET  /workflows/{name}/meta         workflow metadata
GET  /workflows                     list available workflows
GET  /healthz                       health check
```

### OpenAI-Compatible API (from 003)

```
POST /v1/images/generations   text-to-image
POST /v1/images/edits         image+text workflows
GET  /v1/models               list workflows as OpenAI models
```

Workflows opt into OpenAI exposure via a `.meta.json` sidecar that maps OpenAI params (prompt, size, quality) to ComfyUI node IDs and fields. The metadata schema is in [003-openai-image-api-adapter.md](003-openai-image-api-adapter.md).

The adapter reuses the same pool routing as the native API: it translates the OpenAI request into workflow input overrides, routes to the correct pool, and translates the response back.

### Jobs API

An async jobs API (`/v1/jobs`) backed by Redis was added later, behind `ENABLE_JOBS_API`. See [010-jobs-api.md](010-jobs-api.md).

## Layer 5: Observability & Scaling

### Metrics

The dispatcher exposes Prometheus metrics at `/metrics`. As built, the main series are:

- `dispatcher_requests_total`, `dispatcher_request_duration_seconds` (by workflow, pool, endpoint)
- `dispatcher_pool_queue_depth`, `dispatcher_pool_pods_total`, `dispatcher_pool_info`, `dispatcher_pool_declared_peak_vram_mib`
- `dispatcher_backend_errors_total`, `dispatcher_warmup_total`
- `dispatcher_workflow_missing_vram_annotation_total`
- Jobs: `dispatcher_jobs_total`, `dispatcher_jobs_active`, `dispatcher_job_duration_seconds`, `dispatcher_reaper_runs_total`, `dispatcher_reaper_jobs_timed_out_total`, plus Redis and S3 operation counters

### Queue-Depth-Aware Routing

Within a pool, the dispatcher routes to the least-loaded pod (`internal/router/podregistry.go`):

1. Resolve the headless Service DNS to get individual pod IPs
2. Periodically query each pod's ComfyUI `/queue` endpoint for pending/running counts
3. Route new requests to the pod with the shortest queue, debiting the chosen pod optimistically so that requests arriving between polls don't all pile onto the same pod
4. Skip pods whose `/queue` endpoint is unreachable; fall back to round-robin when no queue data exists yet

The original design argued DNS resolution alone was enough because GPU pod churn is slow. In practice, preemption and rollouts needed faster detection, so an EndpointSlice informer (`internal/podwatcher/`) now supplements DNS polling: terminating pods are drained from routing within a second and new ready pods are picked up immediately.

### Autoscaling (not built)

The design called for a KEDA ScaledObject per pool, scaling on per-pool queue depth from the dispatcher's `/metrics`. This was never built. Replicas are static per pool class (`poolClassDefaults`), and the metrics above are the intended scaling signal for anyone who adds it.

## Workflow Management

### Source of Truth: Git

Workflow JSONs are stored in git (`dispatcher/workflows/`) and mounted into the dispatcher via a ConfigMap (generated by `scripts/sync-workflows.py`). This decouples workflow changes from dispatcher image builds.

```
dispatcher/workflows/
  t2i-qwen.json            # ComfyUI workflow (API format)
  t2i-qwen.meta.json       # OpenAI adapter metadata + resources
  t2i-qwen.warmup.json     # optional asset-free warmup inputs
```

### Deployment Flow

Workflow changes follow a GitOps path:

```
Dashboard / MCP (deploy_workflow)
      │
      ▼
Platform Service
      │
      ▼
Argo Workflow (git bot)
  - clones repo
  - writes workflow JSON to dispatcher/workflows/
  - regenerates the ConfigMap, commits and pushes
      │
      ▼
GitOps sync (ArgoCD)
  - updates the workflows ConfigMap
  - dispatcher hot-reloads
```

No container rebuild. The dispatcher image is generic. Without GitOps, edit the ConfigMap directly; hot reload picks it up.

As it ran, the MCP `deploy_workflow` tool was always offered, and the Argo template substituted the workflow name, workflow JSON and metadata JSON straight into its shell script. The platform service only checked that the JSON parsed. The pod held a GitHub token that could push to the repository, and the platform service has no authentication of its own.

**What to do instead (added for publication).** In this release `deploy_workflow` and `deploy_workflow_status` are opt-in: the platform service registers them only when `ENABLE_DEPLOY_WORKFLOW=true`, and the shipped manifest sets it to `false`. Parameters reach the Argo script only as environment variables, read as quoted shell variables, never as template text inside the script. The workflow name is validated in the platform service and again in the script (lowercase letters, digits and hyphens, at most 63 characters). The default path is manual git: commit the `.json` and `.meta.json` to `dispatcher/workflows/`, run `just sync-workflows`, and let GitOps sync. If you turn the tool on, keep the platform service private and give the template a token scoped to one repository.

### Hot Reload

The dispatcher watches its workflow directory and pool config with fsnotify (debounced), re-runs fingerprinting, recomputes pool assignments, and reconciles. Mutable state is swapped atomically (see Decisions).

## Platform Integration

### Relationship to Platform Service

The platform service and dispatcher are independent services with no runtime dependency on each other. Either can be deployed without the other.

| Concern | Owner |
|---|---|
| Dev instances, workspaces | Platform service |
| Datasets, training, LoRAs | Platform service |
| Model downloads, model inventory | Platform service |
| Production workflow routing | Dispatcher |
| Pool lifecycle (Deployments, Services) | Dispatcher |
| Workflow fingerprinting, pool policies | Dispatcher |
| Production metrics | Dispatcher |

**Optional integrations** (not required):
- The platform service queries the dispatcher for pool status, health and the workflow list (to surface in the dashboard and MCP)
- The platform service triggers workflow deployment via the Argo git bot; this is a git operation, not a dispatcher API call

### MCP Integration

The platform service's MCP server exposes dispatcher state to agents: pool status, the pool advisor, endpoint listing, and `deploy_workflow`. This lets a coding agent reason about the full lifecycle: develop a workflow in a dev instance, train a LoRA, deploy the workflow to production, and check its pool.

## Dispatcher Configuration

Two configuration inputs:

**Pool config** (operator-facing, in gitops, mounted as a ConfigMap): `pool-config.yaml`, shown above. Changing it triggers reconciliation.

**Dispatcher config** (deployment-level, environment variables):

```yaml
NAMESPACE: comfyui                          # namespace for pool resources
WORKFLOWS_DIR: /app/workflows               # mounted workflows ConfigMap
POOL_CONFIG: /app/config/pool-config.yaml   # mounted pool-config ConfigMap
HOT_RELOAD: "true"
COMFYUI_IMAGE: ghcr.io/your-org/comfyui-platform:<tag>   # image for pool pods
MODELS_VOLUME: comfyui-models               # PVC name for shared models
RECONCILE_INTERVAL: 60s                     # periodic drift check (default 60s)
```

`COMFYUI_IMAGE` and `MODELS_VOLUME` are needed to render pool Deployment specs. Without `COMFYUI_IMAGE` the dispatcher runs without a K8s client (useful for local development). See `docs/deploying.md` for the full list, including the Jobs API settings.

## Implementation Phases (as delivered)

- **Phase 1, foundations (done):** ConfigMap-mounted workflows, fsnotify hot reload with debounce, fingerprinting, workflow manifests, `single` and `optimized` policies, client-go integration with scoped RBAC, pool reconciliation, `/system_stats` readiness, multi-pool routing, `/pool-advisor`, `/pools`, `/healthz`, graceful degradation and shutdown.
- **Phase 2a, observability (done):** Prometheus `/metrics`, per-pool and per-workflow series, pool info gauge, KAI scheduler fields on pool pods.
- **Phase 2b, per-pod queue-depth routing (done):** pod registry, queue poller with optimistic debit, least-queue routing, round-robin fallback, health marking, then the EndpointSlice watcher for fast churn handling.
- **Phase 3, OpenAI adapter (done):** `.meta.json` loader, generations, edits, models.
- **Later additions (done):** `per-workflow`, `manual` and `none` policies; declared VRAM and VRAM-range affinity; pool classes; per-pool warmup; output pinning to the producing pod; Jobs API.
- **Phase 4, operator convenience APIs (not built):** `POST /workflows/validate` (fingerprint a workflow and return its would-be pool without committing), `GET /pool-advisor/config?policy=...` (emit the `pool-config.yaml` for a policy), per-pool replica overrides.

### Future Work

- **Autoscaling**: KEDA ScaledObjects per pool on the dispatcher's queue-depth metrics.
- **Workflow validation endpoint**: as in Phase 4.

## Decisions

- **Dispatcher manages its own pools.** The dispatcher creates/updates/deletes pool Deployments and Services directly via client-go, scoped by the `managed-by: dispatcher` label. This keeps it self-contained and independently deployable without the platform service. The platform service manages dev instances; the dispatcher manages production pools. The K8s client code is straightforward and the resource shapes differ, so no shared library is needed.

- **Headless Services for pod discovery.** Pools use headless Services so DNS returns individual pod IPs, and the dispatcher routes per pod by queue depth. An EndpointSlice informer supplements DNS for fast churn. No service mesh required.

- **Single operator config file.** `pool-config.yaml` with the policy and replica settings is the only thing operators touch. Everything else is derived from workflow fingerprinting and each workflow's `.meta.json`.

- **Workflows as ConfigMap, not baked into the image.** Workflow changes are a GitOps-only path (commit JSON, sync the ConfigMap, the dispatcher hot-reloads). The dispatcher image only rebuilds when code changes.

- **Graceful degradation.** The dispatcher starts and serves its API without a K8s client (no `COMFYUI_IMAGE`), without workflows (empty ConfigMap), or without pool config (defaults). This enables local development without a cluster. Prompt submission returns 503 when no pools are configured.

- **Atomic hot-reload.** Mutable state (workflows, manifests, advisor, pool specs, pool config) is held in `atomic.Pointer` values. The reload callback prepares all new state, then swaps pointers. Request handlers always see a consistent snapshot.

- **Metrics and queue-depth routing as separate phases.** Per-pod routing needed a significant router refactor (from "one client per pool" to a pool proxy with per-pod state). Metrics were independent and immediately useful, so they shipped first.

- **Declared VRAM over estimated VRAM.** File-size estimates were too coarse to place pools on the right GPU; an operator-declared, measured peak is authoritative.

## Open Questions

- **ConfigMap size limits.** A single ConfigMap is limited to 1MB. Workflow JSONs are typically 5-50KB, so this supports roughly 20-200 workflows. Warmup files with embedded images eat into this quickly; keep warmups asset-free or move images to object storage. Past the limit, switch to a PVC or object-storage mount.

- **Warmup workflow choice.** A generic "load checkpoint X, generate a tiny image" workflow would work for any checkpoint, but warmup through a real pool workflow also warms its secondary models and LoRAs. As built, warmup uses a real workflow chosen per checkpoint.
