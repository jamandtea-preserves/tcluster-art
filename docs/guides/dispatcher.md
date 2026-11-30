# Dispatcher Guide

The dispatcher is the production API gateway for ComfyUI workflows. It manages GPU-backed ComfyUI pools, routes requests to the least-loaded pod, and exposes a native API, an async Jobs API and an OpenAI-compatible image API.

For the cluster services it needs and the configuration knobs, see [deploying.md](../deploying.md).

## How It Works

```
Client (app, script, Bifrost)
    │
    ▼
Dispatcher (:8080)
    ├── Loads workflow JSONs from a ConfigMap
    ├── Fingerprints workflows (extracts model dependencies)
    ├── Computes pool topology from policy config
    ├── Creates/manages pool Deployments + Services via the K8s API
    ├── Routes requests to the least-loaded pod in the correct pool
    │
    ▼
ComfyUI Pool Pods (GPU, headless Service)
    ├── Run ComfyUI in API mode
    ├── Shared model storage (RWX volume)
    └── One prompt at a time (serial execution)
```

The dispatcher is a CPU-only service. It does not run ComfyUI. It manages and routes to ComfyUI pool pods that run on GPU nodes.

### Model-Aware Pooling

ComfyUI caches base checkpoints (SDXL, Flux, Qwen-Image, etc.) in GPU memory. Loading a checkpoint is slow (10-30s), but once loaded, subsequent requests reuse it. LoRAs are applied dynamically and don't require reloading the base model.

The dispatcher fingerprints each workflow's loader nodes and groups workflows that share a base checkpoint into the same pool. LoRA loaders are transparent to fingerprinting, so a style variant of a workflow joins the warm pool of its base model instead of costing another GPU.

Five pool policies are available (set `policy` in the pool config):

- **`optimized`**: one pool per (base checkpoint, pool class). No cross-model eviction. The recommended setting.
- **`single`**: one pool serves all workflows. Simplest. If workflows use different checkpoints, there's a reload penalty when alternating. A fallback/debug mode.
- **`per-workflow`**: one pool per workflow.
- **`manual`**: workflows are placed in the pool named by `resources.pool` in their `.meta.json`; unassigned workflows go to a fallback pool.
- **`none`**: no pools. All pool Deployments are deleted.

The `/pool-advisor` endpoint shows what each policy would produce for the current workflow set.

### VRAM-Aware Placement

Every workflow must declare its peak VRAM in `.meta.json` (`resources.peak_vram_mib`). A pool's peak is the maximum over its workflows. Pool pods get a hard node affinity on the GPU Operator label `nvidia.com/gpu.memory`: greater than `peak - 1` and less than `peak × 2`. This keeps a small pool from squatting on the only large GPU. The scheduler may place a pool on any GPU in that range; nothing picks the smallest one. In practice the declared values were sometimes raised or lowered to steer a pool onto a particular GPU type rather than to match measured need: a bit of a hack (see [rca-2026-04-29](../decisions/rca-2026-04-29-gpu-fleet-migration.md)).

Workflows without `peak_vram_mib` are excluded from pools (and the `dispatcher_workflow_missing_vram_annotation_total` metric counts them), unless the dispatcher is started with `DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB` set to a fallback value.

### Queue-Depth Routing

Each pool runs one or more ComfyUI pods behind a headless Service. The dispatcher resolves pod IPs via DNS, polls each pod's `/queue` endpoint, and routes new requests to the pod with the shortest queue. Dispatches between polls are debited optimistically so a burst does not all land on one pod. If queue data isn't available, it falls back to round-robin.

### Warmup

When a new pool pod becomes ready, the dispatcher runs a warmup prompt on it so the first real request does not pay the model-load cost. By default the warmup workflow is the first workflow (alphabetically) in the pool; override it per checkpoint with `warmupOverrides` or per pool class with `poolClassDefaults.<class>.warmupWorkflow`. A warmup workflow should be asset-free (no `LoadImage` of a file that might not exist on a fresh pod). If a `<workflow>.warmup.json` exists next to the workflow, its inputs (and any small base64 input images) are used for the warmup run. Warmup files live in the workflows ConfigMap, which has a 1 MB limit. Results are counted in `dispatcher_warmup_total`. A failed warmup is logged and counted, but the pod still takes traffic, so watch that metric.

## Workflow Lifecycle

### 1. Build a Workflow

Use a dev instance (via the platform UI or MCP tools) to build and test your ComfyUI workflow. The full ComfyUI web UI is available with all shared models.

### 2. Export as API Format

In ComfyUI, use **Save (API Format)** to export the workflow JSON. This produces a file like:

```json
{
  "1": {
    "class_type": "CheckpointLoaderSimple",
    "inputs": {
      "ckpt_name": "SDXL/sd_xl_base_1.0.safetensors"
    }
  },
  "5": {
    "class_type": "CLIPTextEncode",
    "inputs": {
      "text": "a photo of a cat",
      "clip": ["1", 1]
    }
  }
}
```

Each key is a node ID. The `class_type` identifies the node type, and `inputs` contains the node's parameters. Inputs that reference other nodes use the format `["nodeID", outputIndex]`.

### 3. Deploy the Workflow

There are two ways to deploy a workflow: manually via git (the default), or via an opt-in MCP tool.

**Via git (default):**

```bash
# Add the workflow JSON and its metadata
cp my-workflow_api.json dispatcher/workflows/my-workflow.json
$EDITOR dispatcher/workflows/my-workflow.meta.json

# Regenerate the workflows ConfigMap
python scripts/sync-workflows.py configmap   # writes gitops/production/workflows-configmap.yaml

# Commit and push
git add dispatcher/workflows/my-workflow.* gitops/production/workflows-configmap.yaml
git commit -m "feat: add my-workflow"
git push
```

ArgoCD (or `kubectl apply -k`) updates the `comfyui-workflows` ConfigMap. The dispatcher hot-reloads automatically; no image rebuild is needed. Without GitOps you can also edit the ConfigMap directly.

**Via MCP (opt-in):**

If the operator has set `enable-deploy-workflow: "true"` in the overlay, agents can use the `deploy_workflow` MCP tool. It is off by default because anyone who can reach the platform service could then push to your repository. This runs an Argo workflow that commits the workflow to the repo, pushes, and triggers an ArgoCD sync. The dispatcher hot-reloads within 1-3 minutes. This path assumes a GitOps setup (a git repo, a bot token and an ArgoCD app); see [deploying.md](../deploying.md).

```
deploy_workflow(
  workflow_name: "my-workflow",
  workflow_json: "<the API format JSON>",
  metadata_json: "<the .meta.json content>"
)
```

Use `deploy_workflow_status` to track the deployment progress.

### 4. Add Metadata

Each workflow has a `.meta.json` sidecar. It declares the workflow's resources (required for pooling) and, optionally, how the OpenAI-compatible API maps onto it. If deploying via MCP, pass it as `metadata_json`; if deploying via git, add the file next to the workflow:

```
dispatcher/workflows/
  my-workflow.json           # ComfyUI workflow (API format)
  my-workflow.meta.json      # resources + OpenAI adapter metadata
  my-workflow.warmup.json    # optional warmup inputs
```

`python scripts/sync-workflows.py meta` generates a starting `.meta.json` for workflows that lack one.

```json
{
  "description": "SDXL text-to-image",
  "type": "generation",
  "prompt": {"node": "5", "field": "text"},
  "negative_prompt": {"node": "6", "field": "text"},
  "size": {
    "width": {"node": "2", "field": "width"},
    "height": {"node": "2", "field": "height"}
  },
  "extra": {
    "steps": {"node": "7", "field": "steps"},
    "cfg": {"node": "7", "field": "cfg"},
    "seed": {"node": "7", "field": "seed"}
  },
  "quality_presets": {
    "standard": {"7": {"steps": 20, "cfg": 8}},
    "hd": {"7": {"steps": 40, "cfg": 8.5}}
  },
  "resources": {
    "peak_vram_mib": 12288,
    "peak_vram_source": "measured",
    "pool_class": "critical"
  }
}
```

| Field | Purpose |
|---|---|
| `type` | `"generation"` (text-to-image), `"edit"` (image+text), or `"both"` |
| `prompt` | Maps the OpenAI `prompt` parameter to a ComfyUI text node |
| `negative_prompt` | Optional. Maps to a negative prompt node |
| `size` | Optional. Maps `"1024x1024"` format to width/height node inputs |
| `image` | Required for `edit`. Maps the uploaded image to a `LoadImage` node input |
| `extra` | Optional. Maps additional parameters (steps, cfg, seed) that clients can pass via `extra_body` |
| `quality_presets` | Optional. Maps the OpenAI `quality` parameter to node overrides (e.g., "hd" = more steps) |
| `resources.peak_vram_mib` | Required for pooling. Declared peak VRAM in MiB, including your safety margin. Drives node placement |
| `resources.peak_vram_source` | Optional free-text provenance (e.g. "measured", "estimate") |
| `resources.pool_class` | `critical` (default) or `standard`. Selects the scheduler queue and priority class, and the `poolClassDefaults` entry |
| `resources.pool` | Only for the `manual` policy: the pool to place this workflow in |

Workflows without the OpenAI mapping fields are only accessible via the native and Jobs APIs.

## Using the API

The examples below assume the dispatcher is exposed at `https://comfyui.example.com` behind a gateway that checks an `X-API-Key` header. The dispatcher itself has no authentication; how you expose and protect it is a deployment choice (see [deploying.md](../deploying.md)).

### Native API

The native API gives direct access to ComfyUI workflow execution with full control over node inputs.

**List workflows:**
```bash
curl -H "X-API-Key: $API_KEY" \
  https://comfyui.example.com/workflows
```

**Get a workflow's metadata:**
```bash
curl -H "X-API-Key: $API_KEY" \
  https://comfyui.example.com/workflows/t2i-qwen/meta
```

**Generate an image (synchronous):**
```bash
curl -H "X-API-Key: $API_KEY" \
  -H "Content-Type: application/json" \
  -X POST "https://comfyui.example.com/workflows/t2i-qwen/prompt?wait=true" \
  -d '{
    "inputs": {
      "6": {"text": "a lighthouse on a cliff at sunset"},
      "9": {"seed": 42, "steps": 4}
    }
  }'
```

The `inputs` object overrides specific node inputs. Keys are node IDs (from the workflow JSON), values are field overrides for that node.

Response (`pod` is present only when the jobs system is on; `11` is the workflow's `SaveImage` node):
```json
{
  "prompt_id": "00000000-0000-0000-0000-000000000001",
  "status": "completed",
  "pod": "10.0.0.12",
  "outputs": {
    "11": {
      "images": [
        {"filename": "ComfyUI_00001_.png", "subfolder": "", "type": "output"}
      ]
    }
  }
}
```

**Generate an image (asynchronous):**

> **Known gap (snapshot):** this asynchronous flow works only when the jobs system is disabled.
> When `ENABLE_JOBS_API=true`, a request without `?wait=true` returns the job ID as `prompt_id`, and the
> history endpoint looks that ID up in ComfyUI, which does not know it. Use `?wait=true`, as the
> game did, or the [Jobs API](#jobs-api) for asynchronous work.
```bash
# Submit (returns immediately)
curl -H "X-API-Key: $API_KEY" \
  -H "Content-Type: application/json" \
  -X POST "https://comfyui.example.com/workflows/t2i-qwen/prompt" \
  -d '{"inputs": {"6": {"text": "a mountain landscape"}}}'
# → {"prompt_id": "...", "status": "queued"}

# Poll for completion
curl -H "X-API-Key: $API_KEY" \
  https://comfyui.example.com/workflows/t2i-qwen/history/$PROMPT_ID

# Fetch the image (with jobs off there is no pod to pin; see below)
curl -H "X-API-Key: $API_KEY" \
  "https://comfyui.example.com/workflows/t2i-qwen/output/ComfyUI_00001_.png" \
  -o result.png
```

**Pass the `pod` value back on output fetches** (`?pod=<pod>` on `/output`). The response includes `pod` only when the jobs system is on, where it comes from a synchronous call; with it off, keep pools that serve the native API at one replica. A pool with several replicas has one output directory per pod, and ComfyUI's default output filenames repeat across pods. Without `?pod=`, the fetch is routed to any pod in the pool and can return another job's image with the same filename. With it, the dispatcher serves the file only if that pod is still in the workflow's pool, and returns 404 otherwise rather than reading from another replica. See [014](../decisions/014-dispatcher-output-integrity.md).

**Upload an input image** (for workflows with a `LoadImage` node):
```bash
curl -H "X-API-Key: $API_KEY" \
  -X POST "https://comfyui.example.com/workflows/edit-qwen/upload" \
  -F image=@input.png
# → {"name": "input.png", "subfolder": "", "type": "input"}
```

Then reference the returned `name` in the `LoadImage` node's `image` input. The upload goes to one pod in the pool; for multi-replica pools prefer the Jobs API, which carries the file with the job.

### Jobs API

When the dispatcher runs with `ENABLE_JOBS_API=true` and a Redis endpoint (`REDIS_ENDPOINT`), it serves a job-oriented API. Jobs are stored in Redis, executed by a worker inside the dispatcher, and their inputs and outputs are written to object storage (`IMAGES_BUCKET`, required: the dispatcher refuses to start with jobs on and no bucket). When the Jobs API is on, native `/workflows/{name}/prompt` requests are also run through the job system. See [010](../decisions/010-jobs-api.md) for the design.

**Create a job** (multipart form):
```bash
curl -H "X-API-Key: $API_KEY" \
  -X POST "https://comfyui.example.com/v1/jobs" \
  -F workflow=edit-qwen \
  -F 'inputs={"8": {"prompt": "make it a watercolor painting"}, "6": {"image": {"$file": "photo.png"}}}' \
  -F file=@photo.png \
  -F idempotency_key=req-0001 \
  -F deadline_seconds=300
```

| Field | Required | Description |
|---|---|---|
| `workflow` | yes | Workflow name |
| `inputs` | yes | JSON node overrides, as in the native API. `{"$file": "<name>"}` is replaced with the uploaded file of that name |
| `file` | no | One or more files, referenced from `inputs` by filename |
| `labels` | no | JSON object (max 4096 bytes) stored with the job and its events |
| `idempotency_key` | no | Kept for 24 hours. Repeating a key with the same `inputs` JSON returns the existing job; with different `inputs` JSON it returns 409. Only the `inputs` text is compared, not the workflow name or the uploaded files, so use a fresh key for every distinct request |
| `deadline_seconds` | no | Default 300, capped at 600 |

Response (202):
```json
{
  "job_id": "00000000-0000-0000-0000-000000000002",
  "status": "accepted",
  "self": "/v1/jobs/00000000-0000-0000-0000-000000000002",
  "deadline": "2026-06-01T12:05:00Z",
  "created_at": "2026-06-01T12:00:00Z"
}
```

**Get a job:** `GET /v1/jobs/{id}` returns the job record: `status`, timestamps, `pool_name`, `pod_ip`, `effective_seed`, `inputs_captured`, `outputs` (each with an `index`, `node_id`, `fetch_url` and `s3_uri`), `error` and the raw ComfyUI history.

**Fetch an output:** `GET /v1/jobs/{id}/outputs/{index}` streams the stored output once the job has completed.

**Cancel a job:** `DELETE /v1/jobs/{id}`.

Expired jobs are timed out by a leader-locked reaper inside the dispatcher.

### OpenAI-Compatible API

Workflows with the OpenAI mapping in `.meta.json` are also accessible via the OpenAI images API.
Bifrost is the gateway used by the companion distribution; image routing through a gateway needs
its own configuration and validation. The dispatcher also accepts clients directly.

**List available models:**
```bash
curl -H "X-API-Key: $API_KEY" \
  https://comfyui.example.com/v1/models
```

**Generate an image:**
```bash
curl -H "X-API-Key: $API_KEY" \
  -H "Content-Type: application/json" \
  -X POST "https://comfyui.example.com/v1/images/generations" \
  -d '{
    "model": "t2i-qwen",
    "prompt": "a lighthouse on a cliff at sunset",
    "size": "1024x1024"
  }'
```

Response (OpenAI format):
```json
{
  "created": 1780000000,
  "data": [
    {
      "url": "/workflows/t2i-qwen/output/ComfyUI_00002_.png",
      "revised_prompt": "a lighthouse on a cliff at sunset"
    }
  ]
}
```

**Using with the OpenAI Python SDK:**
```python
from openai import OpenAI

client = OpenAI(
    base_url="https://comfyui.example.com/v1",
    api_key="your-api-key"
)

response = client.images.generate(
    model="t2i-qwen",
    prompt="a lighthouse on a cliff at sunset",
    size="1024x1024",
    # The SDK merges extra_body into the top level of the request; the
    # dispatcher reads workflow extras from a nested "extra_body" key.
    extra_body={"extra_body": {"seed": 42, "steps": 4}}
)

print(response.data[0].url)
```

**Edit an image (image+text workflows):**
```bash
curl -H "X-API-Key: $API_KEY" \
  -X POST "https://comfyui.example.com/v1/images/edits" \
  -F model=edit-qwen \
  -F prompt="convert to watercolor painting" \
  -F image=@input.png \
  -F size=1024x1024
```

This requires a workflow with `"type": "edit"` (or `"both"`) and an `"image"` field mapping in its `.meta.json`.

### Parameters

| Parameter | API | Description |
|---|---|---|
| `inputs` | Native, Jobs | Direct node overrides: `{"nodeID": {"field": value}}` |
| `prompt` | OpenAI | Text prompt, mapped via metadata |
| `size` | OpenAI | Image dimensions as `"WxH"`, mapped via metadata |
| `quality` | OpenAI | Quality preset name (e.g., "standard", "hd") |
| `n` | OpenAI | Number of images to generate (default 1) |
| `response_format` | OpenAI | `"url"` (default) or `"b64_json"` |
| `extra_body` | OpenAI | Additional params mapped via metadata `extra` field |

## MCP Tools

The platform service's MCP server (usable from Claude Desktop, Claude Code or any MCP client) provides tools for managing the dispatcher without direct API calls or git access. The full tool list is in [getting-started.md](getting-started.md#mcp-tools).

### Workflows & Deployment

| Tool | Description |
|---|---|
| `list_production_workflows` | List deployed workflows with native and OpenAI API URLs |
| `deploy_workflow` | Deploy a workflow via the git bot (commits, pushes, triggers ArgoCD). Only offered with `enable-deploy-workflow: "true"` |
| `deploy_workflow_status` | Check progress of a workflow deployment (same opt-in) |
| `generate_image` | Run a workflow and get the output image inline |

### Pool Management

| Tool | Description |
|---|---|
| `list_pools` | Show active pools with checkpoints, replicas and VRAM |
| `pool_advisor` | Show what each pool policy would produce given current workflows |

### Example: Deploy and Test a Workflow

```
1. Build workflow in a dev instance (start_instance, use ComfyUI UI)
2. Export as API format JSON
3. deploy_workflow(workflow_name="portrait", workflow_json="...", metadata_json="...")
4. deploy_workflow_status(workflow_name="deploy-workflow-1234567890")
5. Wait for completion (~1-3 min)
6. generate_image(workflow="t2i-qwen", inputs={"6": {"text": "a portrait of a woman"}})
7. Image appears inline in the conversation
```

The `generate_image` tool fetches the output image from the dispatcher internally and returns it as an inline image; no API key or external URL access is needed.

## Operational Endpoints

These endpoints are for operators and monitoring, not application clients. The public HTTPRoute
matches only `/v1/` and `/workflows/`, so reach them inside the cluster, for example with
`kubectl -n comfyui port-forward svc/comfyui-dispatcher 8080:80`.

**Health** (also reports Redis reachability when the Jobs API is on):
```bash
curl http://localhost:8080/healthz
```

**Pool advisor**: what each pool policy would produce:
```bash
curl http://localhost:8080/pool-advisor
```

**Current pools**: active pool configuration, checkpoints, workflows and declared VRAM:
```bash
curl http://localhost:8080/pools
```

**Prometheus metrics**:
```bash
curl http://localhost:8080/metrics
```

Key metrics:
- `dispatcher_requests_total{pool, workflow, method, status}`: request counter
- `dispatcher_request_duration_seconds{pool, workflow}`: latency histogram
- `dispatcher_pool_info{pool, vram_source, policy, pool_class}`: pool metadata gauge
- `dispatcher_pool_declared_peak_vram_mib{pool}`: declared peak VRAM per pool
- `dispatcher_pool_queue_depth`, `dispatcher_pool_pods_total`: per-pool load
- `dispatcher_warmup_total`: warmup outcomes
- `dispatcher_jobs_total`, `dispatcher_jobs_active`, `dispatcher_job_duration_seconds`: Jobs API

See [observability.md](observability.md) for the full list.

## Pool Configuration

Pool behavior is controlled by a single ConfigMap, `gitops/production/pool-config.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: comfyui-pool-config
data:
  pool-config.yaml: |
    policy: optimized
    minReplicas: 1
    maxReplicas: 8
    poolClassDefaults:
      critical:
        replicas: 2
      standard:
        replicas: 1
    warmupOverrides:
      qwen_image_2512_fp8_e4m3fn.safetensors:
        workflow: t2i-qwen
    checkpointOverrides:
      qwen_image_edit_2511_bf16.safetensors:
        peakVramMib: 49152
```

| Field | Values | Description |
|---|---|---|
| `policy` | `optimized`, `single`, `per-workflow`, `manual`, `none` | Pool grouping strategy |
| `minReplicas` | integer >= 0 | Default replicas per pool |
| `maxReplicas` | integer >= minReplicas | Maximum replicas per pool |
| `poolClassDefaults.<class>.replicas` | integer | Replicas for pools of that class (overrides `minReplicas`) |
| `poolClassDefaults.<class>.warmupWorkflow` | workflow name | Warmup workflow for pools of that class |
| `warmupOverrides.<checkpoint>.workflow` | workflow name | Warmup workflow for pools using that checkpoint file |
| `checkpointOverrides.<checkpoint>.peakVramMib` | integer | VRAM floor for pools using that checkpoint; the dispatcher takes the max of this and the workflow-declared value |

Changing this file and syncing it (ArgoCD or `kubectl apply -k`) updates the ConfigMap. The dispatcher hot-reloads and reconciles pool Deployments automatically. Replica counts are static per pool class; there is no autoscaling.

Setting `policy: none` tears down all pool pods. The dispatcher continues serving info endpoints but returns 503 for prompt requests.

## Architecture Details

### What the Dispatcher Manages

The dispatcher creates and manages these K8s resources directly (not via GitOps):

- **Deployment** per pool: ComfyUI pods in API mode with one GPU, the shared model volume, VRAM-range node affinity and scheduler labels. Pool Deployments use the `Recreate` strategy, because a rolling update of a one-replica pool can deadlock when only one node can hold it.
- **Headless Service** per pool: `clusterIP: None` for per-pod DNS resolution.

All dispatcher-managed resources carry the label `comfyui.jamandtea.net/managed-by: dispatcher`. The dispatcher also re-checks them periodically and corrects drift.

### GPU Scheduling

On the reference cluster (tcluster), pool pods are scheduled by the [KAI Scheduler](https://github.com/NVIDIA/KAI-Scheduler). The workflow's `pool_class` selects the KAI queue and the PriorityClass: `critical` for production pools, `standard` for lower-priority pools that yield to production. On a cluster without KAI, set `POOL_SCHEDULER=default` on the dispatcher (`pool-scheduler` in the example overlay) and pool pods use the default scheduler with no queue label or PriorityClass. By default pool pods also tolerate the `node.jamandtea.net/preemptible` taint; set `POOL_TOLERATE_PREEMPTIBLE=false` to keep them off preemptible nodes. See [deploying.md](../deploying.md).

### Hot Reload

The dispatcher watches its workflow directory and pool config file for changes. When a ConfigMap is updated, the dispatcher (after a short debounce):

1. Reloads workflows and pool config
2. Re-fingerprints all workflows
3. Recomputes pool policies
4. Reconciles K8s resources (creates/updates/deletes pools)
5. Updates the routing table

No restart is required. An EndpointSlice watcher also removes terminating pods from routing before they go away.

## Further Reading

- [Next-Gen Dispatcher](../decisions/004-next-gen-dispatcher.md): full architecture and design decisions
- [OpenAI Adapter Design](../decisions/003-openai-image-api-adapter.md): detailed metadata schema and proxy configuration
- [Jobs API](../decisions/010-jobs-api.md): job model, Redis layout and reaper
- [Pool Strategy Improvements](../decisions/017-pool-strategy-improvements.md): VRAM headroom, `--highvram` and pool layout lessons
