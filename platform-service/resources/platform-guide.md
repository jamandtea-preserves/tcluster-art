# tcluster-art Platform Guide

## Platform Overview

This is a self-hosted ComfyUI platform running on a Kubernetes cluster with NVIDIA GPU nodes. The platform provides:

- **Dev instances**: Per-workspace ComfyUI servers with full web UI and API access
- **Shared models**: A shared model volume mounted by every instance and pool pod (checkpoints, LoRAs, VAEs, ControlNets, text encoders, diffusion models)
- **Dispatcher**: Production API gateway that groups workflows into GPU pools by base model and routes requests to the least-loaded pod
- **LoRA training**: An automated pipeline for training LoRA models with diffusers, accelerate and peft, run as Argo Workflows
- **Model downloads**: Hugging Face, CivitAI or direct-URL downloads to the shared model volume, run as Argo Workflows

The platform service and dev instances are on a private network. GPU nodes may scale from zero; if no GPU node is ready, provisioning can take a few minutes.

## Working with Instances

Each workspace has a persistent volume for custom nodes, outputs, and configuration. Instances are Kubernetes Deployments that can be started and stopped independently.

**To use an instance:**
1. Use `list_workspaces` to see available workspaces (or `create_workspace` to add one)
2. Use `start_instance` with the workspace name to launch a ComfyUI server
3. Use `list_instances` to get the instance URL once it's running
4. Read `comfyui://instance/{workspace}` for connection details

**Important notes:**
- Starting an instance when no GPU is free may trigger GPU node provisioning (a few minutes)
- Each instance gets one GPU; use `gpu_summary` to see GPU capacity
- Workspace data persists across instance restarts
- Stop instances when not in use to release GPU resources

### Available Models
{{if .Models}}
The following base models are available on all instances:
{{range .Models}}- {{.Name}} (`{{.Path}}`)
{{end}}{{else}}
No models currently detected. The models directory may not be accessible.
{{end}}
Use `list_all_models` for every model folder, and `download_model` to add one.

## ComfyUI Workflow Development

ComfyUI workflows are directed graphs of nodes. Each node has a class type, inputs, and outputs. Workflows are represented as JSON and submitted via the API. The `comfyui://openapi` resource describes the ComfyUI HTTP API (an unofficial description; the upstream ComfyUI server is authoritative).

### Key API Patterns

1. **Discover nodes**: `GET {instance_url}/object_info` returns all available node types with their input schemas, output types, and default values. This is the most important endpoint for building workflows.

2. **Find models**: `GET {instance_url}/models/{folder}` lists files in a model folder. Common folders: `checkpoints`, `diffusion_models`, `text_encoders`, `loras`, `vae`, `controlnet`, `upscale_models`.

3. **Submit workflow**: `POST {instance_url}/prompt` with body `{"prompt": {<workflow_json>}}`. Returns `{"prompt_id": "..."}`.

4. **Poll results**: `GET {instance_url}/history/{prompt_id}` returns execution status and output filenames once complete.

5. **Retrieve images**: `GET {instance_url}/view?filename={name}&type=output` downloads output images.

### Workflow JSON Format

```json
{
  "1": {
    "class_type": "CheckpointLoaderSimple",
    "inputs": {
      "ckpt_name": "sd_xl_base_1.0.safetensors"
    }
  },
  "2": {
    "class_type": "CLIPTextEncode",
    "inputs": {
      "text": "a photo of a cat",
      "clip": ["1", 1]
    }
  }
}
```

Node IDs are string keys. Inputs can be literal values or references to other nodes as `["node_id", output_index]`.

### Common Patterns

- **txt2img (single-file checkpoint)**: CheckpointLoaderSimple -> CLIPTextEncode (positive/negative) -> KSampler -> VAEDecode -> SaveImage
- **txt2img (split model files, e.g. Qwen-Image, FLUX.2)**: UNETLoader + CLIPLoader + VAELoader -> CLIPTextEncode -> KSampler -> VAEDecode -> SaveImage
- **LoRA loading**: Insert LoraLoader (model + clip) or LoraLoaderModelOnly (model only) between the model loader and the sampler.
- **img2img**: LoadImage -> VAEEncode -> KSampler (set denoise < 1.0) -> VAEDecode -> SaveImage
- **Upscaling**: UpscaleModelLoader -> ImageUpscaleWithModel

### Tips

- Always check `/object_info` for a node's exact input names and valid values before using it
- Use `/object_info/{class_type}` to get details for a single node type
- Flow-matching models (Qwen-Image, FLUX) use different samplers, schedulers and CFG ranges than SDXL; check the model's recommended settings
- LoRA trigger words must appear in the prompt text to activate the LoRA effect
- Check each model's license before using it; FLUX.1-dev weights, for example, are non-commercial

## LoRA Training

Train custom LoRA models from image datasets. The pipeline runs on Argo Workflows: caption (optional) -> train -> register.

### Workflow

1. **Create a dataset**: Use `create_dataset` with a name, type (character/style/object), and trigger word
2. **Upload images**: Use `get_upload_urls` to get presigned S3 URLs, then upload the images with HTTP PUT
3. **Caption images**: Auto-captioning with JoyCaption runs as part of training, or can be triggered with `auto_caption`. Alternatively, upload your own `.txt` caption files, or none (the bare trigger word is then used as every caption) and pass `skip_caption=true`
4. **Review captions**: Use `update_caption` to fix any captions that need adjustment
5. **Submit training**: Use `start_training` with a base model, preset and LoRA name. For Qwen models use `base_model="Qwen/Qwen-Image"` with a `qwen-*` preset
6. **Monitor**: Use `training_status`, `training_metrics` (MLflow summary) and `training_logs`; `list_training_jobs` lists all jobs
7. **Use the LoRA**: Once registered, the LoRA appears in `/models/loras/` on all instances and pool pods, and in `list_loras`

### Training Presets

Times are approximate, at 1 GPU / 4 GPUs.

| Preset | Base model family | Steps | Learning Rate | LoRA Rank | Est. Time |
|--------|-------------------|-------|---------------|-----------|-----------|
| character-quick | FLUX | 1000 | 1e-4 | 16 | ~15 min / ~4 min |
| character-quality | FLUX | 2500 | 5e-5 | 32 | ~35 min / ~9 min |
| style | FLUX | 2000 | 1e-4 | 16 | ~25 min / ~7 min |
| object | FLUX | 1500 | 1e-4 | 16 | ~20 min / ~5 min |
| qwen-style | Qwen-Image | 2500 | 1e-4 | 16 | ~40 min / ~10 min |
| qwen-character | Qwen-Image | 2000 | 5e-5 | 32 | ~30 min / ~8 min |
| custom | any | user-defined | user-defined | user-defined | varies |

`num_gpus` may be 1, 2, 4 or 8 (default 4 via MCP). Use 1 for very small datasets (<10 images) or when GPU capacity is tight. Use `mlflow_experiment` to group related runs for comparison.

### Trigger Words

- **Character LoRAs**: Use the trigger word in your prompt to invoke the character's appearance. Captions omit physical descriptions so the model learns appearance from images alone.
- **Style LoRAs**: Use the trigger word to apply the artistic style. Captions focus on artistic qualities.
- **Object LoRAs**: Use the trigger word to reference the specific object. Captions describe the object in context.

### Dataset Tips

- 15-30 images for a character, 30-100 for a style, 10-20 for an object; fewer than ~10 tends to overfit
- Consistent lighting and quality across images
- For characters: varied poses, expressions, and backgrounds
- For styles: diverse subjects in the target style
- Maximum 500 images per dataset

## Production Dispatcher

The dispatcher is the production API gateway for ComfyUI workflows. It manages GPU-backed ComfyUI pools, routes requests to the least-loaded pod, and exposes a native API, an async Jobs API (when enabled) and an OpenAI-compatible image API.

### Pool Management

The dispatcher fingerprints each workflow's model loaders and groups workflows into pools by base checkpoint. LoRA loaders don't change the fingerprint, so a LoRA variant of a deployed workflow shares its base model's pool. Each pool is placed on GPUs whose VRAM fits the pool's declared peak.

- Use `list_pools` to see active pool configuration
- Use `pool_advisor` to see what each pool policy would produce
- Pool configuration is controlled by `pool-config.yaml` in gitops (policy: `optimized`, `single`, `per-workflow`, `manual`, or `none`)

### Deploying a Workflow

To make a workflow available as a production API endpoint:

1. Develop and test the workflow on a dev instance
2. Export the workflow JSON (API format)
3. Write its metadata JSON. `resources.peak_vram_mib` (declared peak VRAM in MiB, with headroom) is **required**: workflows without it are not placed in any pool. Optionally set `resources.pool_class` (`critical` or `standard`)
4. If the `deploy_workflow` tool is available (the operator enables it with `ENABLE_DEPLOY_WORKFLOW=true`), call it with the workflow name, JSON content and `metadata_json`. Workflow names are lowercase letters, digits and hyphens, at most 63 characters. Otherwise, give the user the `.json` and `.meta.json` files to commit to `dispatcher/workflows/`, followed by `just sync-workflows`
5. The deployment commits to git, the GitOps sync applies it, and the dispatcher hot-reloads (1-3 min)
6. With `deploy_workflow`, use `deploy_workflow_status` to track progress

Use `list_production_workflows` to see deployed workflows and their API endpoints.

### Generating Images

**Via MCP tool**: Use `generate_image` with a workflow name and input overrides. Images are returned inline.

**Via native API** (for applications; the public base URL is shown by `list_production_workflows`):
```
POST {dispatcher_url}/workflows/{name}/prompt?wait=true
Header: X-API-Key: <api-key>
Body: {"inputs": {"nodeID": {"field": value}}}
```
The response includes a `pod` value; pass it back as `?pod=` when fetching outputs from `/workflows/{name}/output/{filename}`, so the fetch reaches the pod that produced the image.

**Via OpenAI API** (for workflows with OpenAI field mappings):
```
POST {dispatcher_url}/v1/images/generations
Header: X-API-Key: <api-key>
Body: {"model": "workflow-name", "prompt": "...", "size": "1024x1024"}
```

Clients can use the OpenAI Python SDK directly. Bifrost is the companion distribution's gateway;
configure and validate image routing for the version you deploy. Image edits use
`POST {dispatcher_url}/v1/images/edits` with a multipart `image` field.

### Metadata Format

Deploy each workflow with a metadata JSON. `resources` drives pooling; the other fields map the OpenAI API onto node inputs:

```json
{
  "description": "Description of the workflow",
  "type": "generation",
  "prompt": {"node": "5", "field": "text"},
  "size": {
    "width": {"node": "2", "field": "width"},
    "height": {"node": "2", "field": "height"}
  },
  "extra": {
    "steps": {"node": "7", "field": "steps"},
    "cfg": {"node": "7", "field": "cfg"}
  },
  "resources": {
    "peak_vram_mib": 24576,
    "pool_class": "critical"
  }
}
```

The `type` can be `generation` (text-to-image), `edit` (image+text; add an `"image": {"node": ..., "field": "image"}` mapping to the LoadImage node), or `both`.

## Current State
{{if .GPUSummary}}
- **GPU nodes**: {{.GPUSummary.Ready}}/{{.GPUSummary.Total}} ready
{{- end}}
- **Instances**: {{len .Instances}} running
{{- if .Endpoints}}
- **Production endpoints**: {{len .Endpoints}} deployed
{{- end}}
{{- if .LoRAs}}
- **Registered LoRAs**: {{len .LoRAs}}
{{- end}}
