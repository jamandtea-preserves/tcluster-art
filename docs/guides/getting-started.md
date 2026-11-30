# Getting Started

## Overview

The platform covers the main steps of image generation on a Kubernetes GPU cluster: development instances for building workflows, LoRA training for custom models, and a production dispatcher for serving workflows as API endpoints. All of these are accessible through the platform UI, REST APIs, and an MCP server for AI agent integration.

In short: a **workspace** is a disk in the cloud where you save your work. You start a ComfyUI
**instance** from it when you need a GPU, and stop it when you are done; the workspace stays. Every
instance sees the same shared **models**. Finished workflows are served by the **dispatcher** for
applications to call.

This guide assumes the platform is already installed. For the cluster services it needs and how to configure them, see [deploying.md](../deploying.md). The examples use `platform.example.com` for the platform service and `comfyui.example.com` for the public dispatcher route; substitute your own.

> **The platform service has no authentication of its own.** It can start GPU instances, write to the shared model volume and submit training jobs. Expose it only on a private network (a VPN or tailnet, an internal load balancer, or `kubectl port-forward`), never on the public internet. The same applies to its MCP endpoint.

## MCP Server: AI Agent Integration

The platform includes an MCP (Model Context Protocol) server that gives AI agents access to most of the platform. An agent can start GPU instances, build and test workflows, train LoRAs, download models and generate images without leaving the conversation, and deploy workflows to production if the operator enables it.

### Connecting

The MCP server is served by the platform service at the `/mcp` path:

```
http://platform.example.com/mcp
```

It speaks Streamable HTTP. For Claude Desktop or Claude Code, add it as a Streamable HTTP MCP server in your client config.

### MCP Tools

The MCP server provides 25 tools, plus `deploy_workflow` and `deploy_workflow_status` when the operator enables them.

**Development Instances**

| Tool | Description |
|---|---|
| `list_workspaces` | List all workspaces with their persistent volumes |
| `create_workspace` | Create a new workspace (provisions a persistent volume for custom nodes and outputs) |
| `list_instances` | List all dev instances with status and URLs |
| `start_instance` | Launch a GPU-backed ComfyUI instance for a workspace (GPU nodes may take a few minutes if cold) |
| `stop_instance` | Stop an instance (workspace data is preserved) |
| `gpu_summary` | Show current GPU node capacity: how many GPU nodes are provisioned and ready |

**Models**

| Tool | Description |
|---|---|
| `list_all_models` | List all models on the shared model volume, grouped by folder (checkpoints, loras, vae, controlnet, clip, text_encoders, diffusion_models, ...) |
| `download_model` | Download a model from Hugging Face, CivitAI or a direct URL to shared storage (runs as an Argo workflow) |
| `download_status` | Check progress of a model download |

**LoRA Training**

| Tool | Description |
|---|---|
| `list_datasets` | List training datasets with type, trigger word, image count and status |
| `create_dataset` | Create a new dataset (S3-backed, with trigger word) |
| `get_upload_urls` | Get presigned S3 PUT URLs for uploading training images (max 500 per dataset) |
| `update_caption` | Edit a caption for a training image |
| `auto_caption` | Start a JoyCaption captioning job (an Argo workflow) for a dataset |
| `start_training` | Submit a LoRA training job (presets: `character-quick`, `character-quality`, `style`, `object`, `qwen-style`, `qwen-character`, `custom`; `num_gpus` 1, 2, 4 or 8) |
| `training_status` | Check a training job's workflow phase and step statuses |
| `list_training_jobs` | List queued, running, completed and failed training jobs |
| `training_metrics` | Summarize MLflow metrics for a training job (needs MLflow) |
| `training_logs` | Tail the trainer pod's stdout |
| `list_loras` | List trained and registered LoRA models |

**Production Dispatcher**

| Tool | Description |
|---|---|
| `list_endpoints` | List deployed production workflow endpoints |
| `list_production_workflows` | List deployed workflows with native API URLs and OpenAI API availability |
| `list_pools` | Show active ComfyUI pools (checkpoints, workflows, replicas, VRAM) |
| `pool_advisor` | Show what each pool policy would produce for the current workflows |
| `deploy_workflow` | Deploy a workflow via the git bot (commit, push, ArgoCD sync). Opt-in: only offered with `enable-deploy-workflow: "true"` |
| `deploy_workflow_status` | Check deployment progress |
| `generate_image` | Run a workflow through the dispatcher and view the image inline |

### MCP Resources

| Resource | Content |
|---|---|
| `comfyui://guide` | A platform guide for agents, rendered live with current instances, available models and GPU capacity |
| `comfyui://openapi` | An unofficial OpenAPI description of the ComfyUI HTTP API, so an agent can call a dev instance directly |
| `comfyui://instance/{workspace}` | Status and URL of one workspace's dev instance |

### Example: Full Lifecycle with an Agent

An AI agent can drive most of the workflow:

```
1. create_workspace("portrait-project")
2. start_instance(workspace="portrait-project")
   → Instance starts on a GPU node, ComfyUI UI available

3. [Agent or artist builds the workflow in ComfyUI]

4. [Commit the workflow and its .meta.json to dispatcher/workflows/
    and push; or, if the operator enabled it, deploy_workflow(...)]
   → GitOps syncs, dispatcher hot-reloads

5. generate_image(workflow="portrait-v1", inputs={"5": {"text": "a portrait"}})
   → Image appears inline in the conversation

6. [Iterate on the workflow, redeploy, test again]

7. stop_instance(workspace="portrait-project")
```

Or for training a custom LoRA:

```
1. create_dataset(name="mystyle", type="style", trigger_word="mystyle")
2. get_upload_urls(dataset_id="...", filenames=["img1.png", "img2.png", ...])
3. [Upload images to the presigned URLs]
4. start_training(
     dataset_id="...", base_model="Qwen/Qwen-Image",
     preset="qwen-style", lora_name="mystyle-v1"
   )
   → Caption → Train → Register pipeline runs on GPU
5. training_status(workflow_name="...")
6. training_metrics(workflow_name="...")
7. list_loras()
   → mystyle-v1 is registered and on the shared model volume
```

See [lora-training.md](lora-training.md) for presets, captioning and model licenses.

## Building & Testing a Workflow

### Via the Platform UI

1. **Open the platform UI** at `http://platform.example.com/` (on your private network).

   The platform has tabs for **Instances** (workspaces and their dev instances), **Models**, **Datasets**, **LoRA Training**, **Workflows** and **MCP**.

2. **Create a workspace**: give it a name and click Create, or select an existing one.

   A workspace is your persistent storage (50 GiB by default). It holds your custom nodes, saved outputs, and input files. Each workspace gets its own volume that survives instance restarts. All workspaces share the same pool of models (checkpoints, LoRAs, VAEs, etc.).

3. **Launch your instance**: click Start. A GPU node summary shows available capacity. If no GPU is free and your cluster autoscales GPU nodes, a new node is provisioned (typically a few minutes).

4. **Open ComfyUI**: once the instance is running, click the link to open the full ComfyUI web UI.

5. **Build your workflow**: create and test your ComfyUI workflow as usual. The shared models are already available under the standard model paths.

   The **Models** tab lists the shared models, and new ones can be downloaded by Hugging Face ID or
   URL without starting an instance (screenshots from April 2026):

   ![The Models tab listing shared checkpoints such as SDXL and FLUX.1 files with their sizes.](../images/ui-models.png)

   ![The Download Model form: source (Hugging Face model ID or URL), destination folder and optional file name.](../images/ui-download-model.png)

6. **Export your workflow**: when you're happy with it, use ComfyUI's **Save (API Format)** to get the workflow JSON.

### Via an AI Agent

An agent (Claude Code, Claude Desktop or another MCP client) can also build workflows programmatically:

1. Use `start_instance` to launch a dev instance.
2. The ComfyUI API is available at the instance URL. The agent can query available nodes, construct workflow JSON, and test it by submitting prompts directly.
3. The `comfyui://openapi` MCP resource describes the ComfyUI HTTP API for reference.

> **Heads up:** if your dev instances run on preemptible GPU nodes, they can be interrupted at any time. Save your work frequently. Your workspace data persists, but the running instance does not.

## Deploying a Workflow to Production

Once your workflow is tested and ready, deploy it to the dispatcher. Every workflow needs a `.meta.json` with at least `resources.peak_vram_mib`; see the [Dispatcher Guide](dispatcher.md#4-add-metadata).

### Via Git (default)

```bash
# Add the workflow JSON and its metadata
cp my-workflow_api.json dispatcher/workflows/my-workflow.json
$EDITOR dispatcher/workflows/my-workflow.meta.json

# Regenerate the workflows ConfigMap
python scripts/sync-workflows.py configmap

# Commit and push
git add dispatcher/workflows/ gitops/production/workflows-configmap.yaml
git commit -m "feat: add my-workflow"
git push
```

ArgoCD (or `kubectl apply -k`) updates the ConfigMap. The dispatcher hot-reloads automatically; no image rebuild is needed. We kept production workflows in git so that they could not be changed by accident.

### Via MCP (opt-in)

If the operator has enabled it (`enable-deploy-workflow: "true"`; off by default), use `deploy_workflow` with the workflow name, JSON content, and metadata. The tool runs a git bot that commits to the repo, pushes, and triggers an ArgoCD sync. The workflow is live within 1-3 minutes. This path assumes GitOps; see [deploying.md](../deploying.md).

Track progress with `deploy_workflow_status`. Test the deployed workflow with `generate_image`.

## Using the Production API

The examples assume the dispatcher is exposed at `https://comfyui.example.com` behind a gateway that checks an `X-API-Key` header. The dispatcher has no authentication of its own.

**Native API: generate an image**
```bash
curl -H "X-API-Key: $API_KEY" \
  -H "Content-Type: application/json" \
  -X POST "https://comfyui.example.com/workflows/t2i-qwen/prompt?wait=true" \
  -d '{"inputs": {"6": {"text": "a lighthouse on a cliff at sunset"}}}'
```

**OpenAI-compatible API** (for workflows whose `.meta.json` maps the OpenAI fields):
```bash
curl -H "X-API-Key: $API_KEY" \
  -H "Content-Type: application/json" \
  -X POST "https://comfyui.example.com/v1/images/generations" \
  -d '{"model": "t2i-qwen", "prompt": "a lighthouse on a cliff at sunset", "size": "1024x1024"}'
```

See the [Dispatcher Guide](dispatcher.md) for the full API reference (including the Jobs API), metadata format, pool configuration, and operational details.
