# Design: OpenAI-Compatible Image API Adapter

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. `/v1/images/generations`, `/v1/images/edits` and `/v1/models` are served by the dispatcher from per-workflow `.meta.json` files, nearly as written here. Edits upload the input image to the pool pod (option 1 below); when the Jobs API is enabled the OpenAI handlers run through it.

Builds on: [002-dispatcher-architecture.md](002-dispatcher-architecture.md)

## Motivation

Many teams already route model traffic through an OpenAI-compatible gateway such as Bifrost that gives them:
- A single API surface for all consumers
- Telemetry and usage tracking
- Integration with their observability stack

ComfyUI workflows sit outside this ecosystem behind a bespoke API (`POST /workflows/{name}/prompt`). Exposing workflows as OpenAI-compatible image endpoints lets them register as gateway models and get unified routing, telemetry, and observability for free.

## Design

Add an OpenAI-compatible adapter layer to the dispatcher that translates between the standard image API and the existing workflow dispatch logic. The adapter runs alongside the `/workflows/` API, with no breaking changes.

### Endpoints

Two OpenAI image endpoints, both synchronous (always wait for completion):

| Endpoint | Use Case | Input |
|----------|----------|-------|
| `POST /v1/images/generations` | Text-to-image workflows | Text prompt only |
| `POST /v1/images/edits` | Image+text workflows (style transfer, img2img) | Image(s) + text prompt |

### Workflow Metadata

Each workflow needs a small metadata sidecar that maps OpenAI API params to ComfyUI node IDs. It lives alongside the workflow JSON:

```
dispatcher/workflows/
  t2i-qwen.json            # ComfyUI workflow (API format)
  t2i-qwen.meta.json       # OpenAI adapter metadata
```

Workflows without a `.meta.json` are not exposed via the OpenAI endpoints; they remain accessible only through the `/workflows/` API.

#### Metadata Schema

```json
{
  "description": "Qwen-Image text-to-image",
  "type": "generation",
  "prompt": {
    "node": "2",
    "field": "text"
  },
  "negative_prompt": {
    "node": "4",
    "field": "text"
  },
  "size": {
    "width": { "node": "5", "field": "width" },
    "height": { "node": "5", "field": "height" }
  }
}
```

For image+text (edit) workflows:

```json
{
  "description": "Single-reference image edit",
  "type": "edit",
  "prompt": {
    "node": "2",
    "field": "text"
  },
  "image": {
    "node": "10",
    "field": "image"
  },
  "size": {
    "width": { "node": "5", "field": "width" },
    "height": { "node": "5", "field": "height" }
  }
}
```

The `type` field determines which endpoint(s) the workflow is registered on:
- `"generation"` → `/v1/images/generations`
- `"edit"` → `/v1/images/edits`
- `"both"` → available on both (the workflow handles optional image input)

As built, the same file also carries a `resources` block (`peak_vram_mib`, `pool_class`, optional `pool`) that drives pool placement; see [004-next-gen-dispatcher.md](004-next-gen-dispatcher.md).

#### Extra Parameters

ComfyUI workflows expose many knobs not covered by the OpenAI API (sampler, steps, CFG, seed, LoRA weights, etc.). An optional `extra` section maps additional params:

```json
{
  "extra": {
    "steps": { "node": "3", "field": "steps" },
    "cfg": { "node": "3", "field": "cfg" },
    "seed": { "node": "3", "field": "seed" },
    "sampler": { "node": "3", "field": "sampler_name" }
  }
}
```

Clients pass these via OpenAI's `extra_body` (which gateways forward):

```python
client.images.generate(
    model="comfyui/t2i-qwen",
    prompt="a lighthouse on a cliff at sunset",
    size="1024x1024",
    extra_body={"steps": 30, "cfg": 8.5, "seed": 12345}
)
```

### Request/Response Translation

#### `/v1/images/generations`

**Request** (OpenAI format):
```json
{
  "model": "t2i-qwen",
  "prompt": "a lighthouse on a cliff at sunset",
  "size": "1024x1024",
  "n": 1,
  "response_format": "b64_json"
}
```

**Adapter translates to** (existing dispatcher logic):
1. Look up workflow `"t2i-qwen"` and its `.meta.json`
2. Build input overrides from the metadata mappings:
   ```json
   {
     "2": {"text": "a lighthouse on a cliff at sunset"},
     "5": {"width": 1024, "height": 1024}
   }
   ```
3. Call `mergeInputs()` + `QueuePrompt()` + `pollForCompletion()`
4. Fetch the output image from ComfyUI's `/view` endpoint
5. Return an OpenAI-format response

**Response** (OpenAI format):
```json
{
  "created": 1710806400,
  "data": [
    {
      "b64_json": "<base64-encoded-image>",
      "revised_prompt": "a lighthouse on a cliff at sunset"
    }
  ]
}
```

If `response_format` is `"url"`, return a URL pointing to the dispatcher's output endpoint:
```json
{
  "data": [
    {
      "url": "https://comfyui.example.com/workflows/t2i-qwen/output/output_00001_.png"
    }
  ]
}
```

#### `/v1/images/edits`

**Request** (multipart form):
```
POST /v1/images/edits
Content-Type: multipart/form-data

model=edit-qwen
image=@input.png
prompt=convert to watercolor painting
size=1024x1024
```

**Adapter translates to:**
1. Look up workflow `"edit-qwen"` and its `.meta.json` (must have `type: "edit"` or `"both"`)
2. Upload the image to the selected ComfyUI pool pod via its `/upload/image` endpoint
3. Build input overrides, setting the `image` mapping to the uploaded filename
4. Dispatch and wait as above, on the same pod that received the upload

#### `GET /v1/models`

Exposes a models listing so gateway auto-discovery works:

```json
{
  "data": [
    {
      "id": "t2i-qwen",
      "object": "model",
      "owned_by": "comfyui",
      "description": "Qwen-Image text-to-image"
    }
  ]
}
```

This is derived from the set of workflows that have `.meta.json` files.

### `n` Parameter (Multiple Images)

When `n > 1`, the adapter queues `n` separate prompts and waits for all to complete. If the metadata maps a `seed`, each iteration increments it; otherwise a random seed is injected so the images differ. This matches how ComfyUI works: each prompt produces one set of outputs.

### `quality` Parameter

Maps to workflow-specific presets defined in metadata:

```json
{
  "quality_presets": {
    "low":      { "3": { "steps": 10, "cfg": 5.0 } },
    "medium":   { "3": { "steps": 20, "cfg": 7.0 } },
    "high":     { "3": { "steps": 40, "cfg": 8.5 } },
    "standard": { "3": { "steps": 20, "cfg": 7.0 } },
    "hd":       { "3": { "steps": 40, "cfg": 8.5 } }
  }
}
```

If not defined in metadata, `quality` is ignored.

### Proxy Configuration

The dispatcher speaks the OpenAI image API contract. Bifrost is the gateway in the companion
distribution; no gateway is installed or configured by this repository. Configure image routing
using the documentation for the gateway version you deploy, then test generations, edits,
authentication and telemetry end to end. That integration was not validated during release
preparation.

The upstream endpoints are `/v1/images/generations`, `/v1/images/edits` and `/v1/models` on
`http://comfyui-dispatcher.comfyui.svc.cluster.local:80`. Upstream model names are workflow names,
such as `t2i-qwen` and `edit-qwen`; a proxy alias needs an explicit mapping to those names.
The in-cluster dispatcher has no authentication. The example public route uses `X-API-Key`
authentication at Envoy Gateway; a proxy must supply that header if it uses the public route.
See [the dispatcher guide](../guides/dispatcher.md#openai-compatible-api) for direct client calls.

## Architecture

```
Client
  │
  ▼
OpenAI-compatible gateway (telemetry, auth, routing)
  │
  ▼
Dispatcher
  ├── /v1/images/generations  ─┐
  ├── /v1/images/edits         ├── OpenAI adapter
  ├── /v1/models              ─┘
  ├── /workflows/...           ── native API (unchanged)
  │
  ▼
ComfyUI Pool (:8188)
```

## Implementation

New files:
- `internal/handler/openai.go`, `internal/handler/openai_handlers.go`: adapter handlers for `/v1/images/generations`, `/v1/images/edits`, `/v1/models`
- `internal/handler/openai_types.go`: OpenAI request/response types
- `internal/config/metadata.go`: `.meta.json` loader and validation

Modified files:
- `internal/handler/handler.go`: registers the routes on the mux
- `internal/config/config.go`: loads `.meta.json` alongside workflow JSON
- `cmd/dispatcher/main.go`: passes metadata to the handler

## Open Questions (as resolved)

- **Image input mechanism for edits.** ComfyUI's `LoadImage` node loads from its local `input/` directory by filename. Options were (1) upload to the pool pod via `/upload/image` and reference by filename, (2) a base64-aware custom node, or (3) a shared volume. **Built: option 1.** The upload pins the request to that pod; see [014-dispatcher-output-integrity.md](014-dispatcher-output-integrity.md) for why output fetches must be pinned too.

- **Timeout for sync responses.** The OpenAI API is synchronous, and long workflows can exceed a short poll timeout. Make it configurable and generous for the OpenAI endpoints; the Jobs API ([010-jobs-api.md](010-jobs-api.md)) is the better fit for long-running work.

- **Output image selection.** ComfyUI workflows can produce multiple output images (from multiple `SaveImage` nodes). Options: return the first image, let metadata name the primary output node, or return all images as multiple `data[]` entries.

- **Model name format.** The OpenAI `model` field is the bare workflow name (`"t2i-qwen"`). A `comfyui/` prefix, if wanted, is added at the gateway config level.

- **Authentication.** The dispatcher has no auth of its own. Put it behind a gateway that enforces an API key (the reference manifests use an Envoy Gateway `SecurityPolicy`). If an upstream proxy sends `Authorization: Bearer`, configure the gateway to accept that header or have the proxy send the key in the expected header.

## Future Work

- **Concurrent request handling.** ComfyUI processes prompts sequentially on its internal queue, so concurrent requests stack up per pod. The dispatcher handles many in-flight requests (Go's HTTP server is concurrent and polling is per request), but clients see queuing latency when a pool is busy. Exposing queue depth or estimated wait time would help callers.

- **Transparent auto-scaling.** Scale ComfyUI pools horizontally on demand. This is non-trivial (GPU scheduling, model-loading cold start, KEDA/HPA integration) and warrants its own design. Not built.

- **Job queue API.** An async job API (submit, status, results) for batch workloads and clients that don't want to hold a connection open. Built later as [010-jobs-api.md](010-jobs-api.md).
