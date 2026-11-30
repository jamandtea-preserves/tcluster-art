# 012: Named, Typed Workflow Outputs

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Designed, not built. What exists today is narrower: the Jobs API keeps the raw ComfyUI history as an escape hatch ([010](010-jobs-api.md)), and `.meta.json` can carry an opaque `animation_plan_template` blob that `GET /workflows/{name}/meta` returns verbatim. Re-check the mechanics below against the current code before building them.

## Context

A ComfyUI graph can produce several outputs: images from `SaveImage` nodes, strings from text nodes, and JSON from custom nodes. The `/history/{prompt_id}` response returns all of them keyed by **node ID**, an opaque integer from the graph editor. A client that wants "the scene image, its depth map and a JSON layout description" from one run has to hardcode node IDs and parse ComfyUI's raw structure.

Compositing clients are the common case. Anything that layers, animates or post-processes generated images wants several named artifacts from a single execution.

## Decision (proposed)

Add an `outputs` manifest to the workflow's `.meta.json` that names and types each output node:

```json
{
  "outputs": {
    "image":     { "node": "9",  "type": "image", "primary": true },
    "depth_map": { "node": "14", "type": "image" },
    "layout":    { "node": "22", "type": "json" }
  }
}
```

| Field | Required | Meaning |
|---|---|---|
| `node` | yes | ComfyUI node ID that produces the output |
| `type` | yes | `image`, `text` or `json` |
| `description` | no | Human-readable note |
| `primary` | no | The output the OpenAI-compatible endpoints return. Defaults to the first image. |

When a manifest exists, the native API returns named outputs instead of node IDs:

- **Images** come back as dispatcher URLs (pinned to the producing pod, or served from object storage).
- **Text and JSON** are inlined. JSON that fails to parse falls back to the raw string.
- **A declared node missing from the run** is omitted, not treated as an error.

Workflows without a manifest keep returning the raw blob, so the change is backwards compatible. The OpenAI-compatible endpoints return only the primary image, so clients that need the rest use the native or Jobs API.

## Workflow patterns this would serve

1. **One image plus analysis branches:** a depth estimator on the decoded image and a text or LLM node that emits tags.
2. **Parallel layer generation:** several branches sharing one checkpoint and LoRA, each saving a layer, plus a composed image.
3. **Generate then decompose:** segmentation of a single generated image into layers. This has the most artifacts and the highest latency.

## Open questions

- A variable number of outputs (for example, layers from segmentation) does not fit a fixed manifest. Options are a batch output, a maximum slot count, or `layer_0..N` plus a count field.
- Format negotiation: whether RGBA PNG or a smaller format should be chosen by the workflow or by the caller.
- Whether multi-model branches still fit the VRAM range declared for the pool ([017](017-pool-strategy-improvements.md)).

## Consequences

If built, this would let any graph act as a multi-artifact API without client-side knowledge of node IDs. It overlaps with the Jobs API's raw-history escape hatch, which is the practical workaround until it exists.
