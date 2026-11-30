# 002: A Dispatcher in Front of Shared ComfyUI Pools

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Superseded by [004](004-next-gen-dispatcher.md). The core decision (one dispatcher, shared generic pools, no per-workflow Deployments) still holds. The mechanics described here (workflows baked into the dispatcher image, one undifferentiated pool, a dispatcher with no Kubernetes client) were replaced.

## Context

The first design ([001](001-comfyui-platform.md)) gave every production workflow its own Deployment, Service, HTTPRoute, SecurityPolicy, ExternalSecret and ConfigMap: six objects and one GPU per workflow. In practice:

- **Resource sprawl.** Each workflow held a GPU whether or not anyone called it.
- **Underutilization.** Most workflows were idle most of the time.
- **Operational overhead.** Adding a workflow meant writing and reviewing six manifests.

## Decision

Put one small, CPU-only Go **dispatcher** in front of a **pool** of generic ComfyUI pods running in API mode.

- **One route.** Clients call a single hostname (for example `comfyui.example.com`) behind the cluster's Gateway, with API-key auth applied at the Gateway.
- **The workflow is data, not a deployment.** A workflow is an API-format ComfyUI JSON file. Adding one is a commit and a config reload, with no new Kubernetes objects.
- **Input merging.** Callers send overrides keyed by node ID and field. The dispatcher deep-merges them into the stored graph before forwarding:

  ```json
  { "inputs": { "2": {"text": "a lighthouse at dusk"}, "5": {"width": 1024, "height": 1024} } }
  ```

- **A small native API:** `GET /workflows`, `POST /workflows/{name}/prompt` (async by default, `?wait=true` for sync), `GET /workflows/{name}/history/{prompt_id}` and `GET /workflows/{name}/output/{filename}`.
- **Pool pods are generic.** They mount the shared model volume read-only and load models on demand.

The workflow lifecycle becomes: build it in a dev instance, export it in API format, commit it under `dispatcher/workflows/`, deploy, call it.

## Consequences

- GPU use follows demand across all workflows instead of being reserved per workflow.
- The dispatcher can change backends without changing the client API. That property is what made the later OpenAI-compatible endpoints ([003](003-openai-image-api-adapter.md)) and the Jobs API ([010](010-jobs-api.md)) cheap to add.
- **What went wrong with one shared pool.** Workflows on different base models evicted each other's weights, so a pod switching between two 20B-class models paid a 30-60 s reload on many requests. [004](004-next-gen-dispatcher.md) fixes this by fingerprinting each workflow's base checkpoint and giving each checkpoint its own pool, sized and placed by declared VRAM.
- **Baking workflows into the image** made every workflow change an image build. 004 moved workflows into a ConfigMap that the dispatcher hot-reloads.
- A "compile hot workflows to TensorRT or plain diffusers" path was considered and dropped. It is out of scope for this project.
