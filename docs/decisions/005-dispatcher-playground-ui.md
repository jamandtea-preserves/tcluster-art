# Design: Workflows Tab & Pool Status UI

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. The Workflows tab, pool status and OpenAI-mode testing landed; the Native-mode submit path is still a placeholder that falls back to the OpenAI-compatible endpoint.

## Overview

Add two features to the platform-service dashboard:

1. **Workflows tab**: lists the dispatcher's workflow endpoints with a metadata-driven form for testing. Select a workflow, fill in parameters (prompt, image, size, etc.), submit, and see the generated image inline. Supports both OpenAI and native API modes.

2. **Pool status indicator**: shows whether dispatcher pools are actually live (pods running, GPU available) rather than only configured. Displayed alongside the endpoints list.

## Motivation

Applications call dispatcher workflows to generate images. Two personas need to test dispatcher endpoints:

- **Application developers** iterate on prompts and inputs to tune workflow responses for their integration. They don't know ComfyUI internals; they think in terms of "enter prompt, upload drawing, see result."
- **Workflow developers** deploy a new workflow and want a quick smoke test to verify it works end-to-end through the dispatcher.

Without a UI, testing requires curl commands or MCP tools. A Workflows tab gives both personas a visual, low-friction way to browse and test endpoints.

The pool status indicator fills a gap: the endpoints list shows configured workflows but gives no indication whether the backing GPU pool is running and ready to serve requests.

## Design

### Pool Status

#### Backend endpoint

```
GET /api/dispatcher/pools
```

Platform-service already has `ListPools()` in `internal/k8s/dispatcher.go` (used by MCP). Expose it as a REST endpoint. The dispatcher's `/pools` response includes the pool name, configured replicas, and associated workflows.

To determine liveness, also check the pool Deployment's ready replicas:

```json
{
  "pools": [
    {
      "name": "default",
      "workflows": ["t2i-qwen", "edit-qwen", "t2i-qwen-style"],
      "min_replicas": 1,
      "max_replicas": 3,
      "ready_replicas": 1,
      "status": "ready"
    }
  ]
}
```

Status values: `ready` (ready_replicas >= 1), `scaling` (replicas > 0 but ready = 0), `offline` (replicas = 0 or pool not found).

#### UI rendering

Move the endpoints list from the Instances tab to the new Workflows tab. Add a pool status badge next to the header:

```
Workflows (3)  ● Pool ready (1/1 pods)
```

Colors: green = ready, yellow = scaling, red = offline.

Per-endpoint status isn't needed, since all workflows in a pool share the same backing pods. Selecting a workflow from the list populates the test form below.

### Workflows Tab

#### Backend endpoints

As built:

```
GET  /api/dispatcher/pools                         → dispatcher /pools + Deployment ready replicas
GET  /api/dispatcher/workflow/{name}/meta          → dispatcher workflow metadata
POST /api/dispatcher/generate                      → dispatcher /v1/images/generations
POST /api/dispatcher/edit                          → dispatcher /v1/images/edits (multipart)
GET  /api/dispatcher/output/{name}/{filename...}   → dispatcher /workflows/{name}/output/{filename}
```

These proxy through platform-service so the dashboard doesn't need direct access to the dispatcher. Most of the plumbing already existed in `k8s/dispatcher.go`. The original design also had a `POST /api/dispatcher/prompt` proxy for native submissions; it was not built.

#### UI layout

New tab: **Workflows** (between LoRA Training and MCP as built).

```
┌─────────────────────────────────────────────────────────────┐
│  Workflow: [dropdown ▼]          API: [● OpenAI] [○ Native] │
│                                                             │
│  ┌─ Form (auto-generated from metadata) ──────────────────┐ │
│  │  Prompt:    [____________________________________]      │ │
│  │  Neg Prompt:[____________________________________]      │ │
│  │  Size:      [512] x [512]    Quality: [standard ▼]     │ │
│  │  Image:     [Choose file...] (edit workflows only)      │ │
│  │  ── Advanced ──                                        │ │
│  │  Steps: [20]  CFG: [8]  Seed: [random]                 │ │
│  └────────────────────────────────────────────────────────┘ │
│                                                             │
│  [Generate]                                    1.2s ✓       │
│                                                             │
│  ┌─ Result ───────────────────────────────────────────────┐ │
│  │                                                        │ │
│  │                   [generated image]                    │ │
│  │                                                        │ │
│  └────────────────────────────────────────────────────────┘ │
│                                                             │
│  ▸ Response JSON                                            │
│  ▸ Request JSON (what was sent)                             │
└─────────────────────────────────────────────────────────────┘
```

#### Form generation from metadata

Each workflow's metadata (from its `.meta.json`) drives the form:

| Metadata field | Form element |
|---|---|
| `prompt` | Textarea |
| `negative_prompt` | Textarea (if present) |
| `size.width` / `size.height` | Number inputs |
| `image` | File upload (if present, marks an edit workflow) |
| `quality_presets` | Dropdown (if present) |
| `extra.*` | Labeled inputs (number for steps/cfg/seed, text otherwise) |

When the user selects a workflow from the dropdown, the form regenerates from that workflow's metadata.

#### API mode toggle

**OpenAI mode** (default, for application developers):
- Builds `{ model, prompt, size, extra_body: {...} }` from the form
- POSTs to `/api/dispatcher/generate` (or `/edit` for image workflows)
- The response includes an image URL, rendered inline

**Native mode** (for workflow developers):
- Shows a JSON editor pre-populated with the `{ inputs: { nodeId: { field: value } } }` structure derived from the metadata mappings
- The user can edit raw JSON
- Intended to POST to a native prompt proxy and poll for completion. As built, it extracts the prompt and submits through the OpenAI-compatible endpoint instead.

#### Result display

- Generated image displayed inline (full size, click to open in a new tab)
- Response time shown
- Collapsible "Response JSON" and "Request JSON" sections for debugging
- Error messages displayed prominently if generation fails

## Implementation

**Backend** (`platform-service/`):
- `internal/handlers/api.go`: the dispatcher proxy endpoints
- `internal/k8s/dispatcher.go`: pool status enrichment

**Frontend** (`platform-service/ui/`):
- `index.html`: Workflows tab button and form containers
- `src/main.js`: workflow tab logic, form generation, API calls, result rendering
- `src/style.css`: Workflows form and result styles

## Not built

- A native prompt proxy (`POST /api/dispatcher/prompt`) with completion polling, so Native mode submits the edited graph inputs as written.
