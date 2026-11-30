# Design: Job-Oriented Dispatcher API

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Phases 1 and 2 landed: `/v1/jobs` behind `ENABLE_JOBS_API`, the Redis job store and events stream, the reaper, and S3 capture of inputs, outputs and `history.json`. The outbox forwarder to an HTTP event receiver, the outbox metrics, and the Phase 3 migration of the legacy endpoints were not built.

**Builds on**: [004-next-gen-dispatcher.md](004-next-gen-dispatcher.md)
**Subsumes (partially)**: [003-openai-image-api-adapter.md](003-openai-image-api-adapter.md) — OpenAI endpoints become thin adapters over this API.

## Overview

Replace the dispatcher's current two-phase native API (`/workflows/{name}/upload` + `/workflows/{name}/prompt` + `/history` + `/output`) with a single job-oriented API (`/v1/jobs`). A job is a server-owned, server-identified unit that spans the entire lifecycle of one ComfyUI prompt: upload, submit, execute, capture, deliver.

This solves three concrete problems with the current dispatcher:

1. **Multi-replica routing is silently broken.** Every endpoint today does an independent `router.ClientForWorkflow` lookup, so `/upload` and the subsequent `/prompt` can land on different pods. Pool maxReplicas is already 6 in production (`gitops/production/pool-config.yaml`); the moment any pool autoscales, the two-phase flow breaks because ComfyUI's input directory is pod-ephemeral (only `/models` is on the shared RWX volume).
2. **Input and output capture into Bento is incomplete and unreliable.** Today's `datapipe.Pipeline` drops records silently on buffer overflow (`dispatcher/internal/datapipe/datapipe.go:108`), emits nothing for `wait=false` submits, emits nothing on failure, and captures zero input bytes. Post-hoc reconstruction of what a client actually sent is impossible.
3. **No server-owned identity spans a client flow.** `prompt_id` is ComfyUI-assigned, arrives *after* submit, and covers neither the uploaded bytes nor the subsequent output fetches. There is no ID to correlate "everything that belonged to this one request."

The three problems share a root cause and share a fix: a durable, server-owned `job_id` that names the whole flow, pins pod routing for the life of the job, and becomes the partition key for event capture.

## Goals

- **Correct routing under any pool size.** Uploading, prompt submit, polling, and output fetching for a single job all hit the same pod, regardless of how many replicas the pool has.
- **Reliable capture.** Every input byte the client sends and every output byte ComfyUI produces is durably persisted to S3 before the client is told the job succeeded. Every state transition emits a structured event to Bento. No silent drops.
- **Flexible payload.** The dispatcher imposes no schema on what flows into or out of a ComfyUI prompt beyond what it needs for routing, file handoff, and capture identity. Workflows that use zero input files, many input files, custom input types, image outputs, text outputs, or mixed outputs all work without dispatcher changes.
- **Opinionated lifecycle.** Jobs have a well-defined state machine, a bounded active deadline, automatic reaping, and structured error shapes. Clients can pattern-match failures; eval frameworks can categorize regressions.
- **Match provider conventions.** Job-shaped async APIs (submit, poll, fetch) match how most hosted image-generation APIs work. Migration cost on the client side is a refactor, not a rewrite.

## Non-Goals

- **No synchronous convenience mode.** The API is async-only. No `wait=true`. Clients that want sync semantics wrap poll-until-done in their adapter. Removing the sync mode eliminates a class of failures where a long-lived HTTP request gets killed by an intermediate load balancer, and matches the shape of other genai providers.
- **No support for fire-and-forget without a job record.** Every submit creates a durable job. There is no "submit and forget" mode. Clients that don't want to track results can ignore the job ID and let TTL reap it.
- **No implicit deduplication in v1.** Same input bytes submitted across two different jobs upload to S3 twice. Content-hashed dedup is a v2 consideration driven by eval-framework usage patterns.
- **No presigned S3 URLs in v1.** Outputs are served via the dispatcher (`GET /v1/jobs/{id}/outputs/{index}`) with S3 as the backing store. Presigned URLs are a v2 optimization when dispatcher bandwidth becomes a concern.
- **No rate limiting in v1.** Backpressure is provided by ComfyUI's own per-pod queue. Explicit 429s wait for real usage data.

## Design Principles

1. **The dispatcher is a thin layer above ComfyUI, not a schema over it.** Client request bodies carry a ComfyUI node-override blob unchanged into the workflow merge. The dispatcher's only transforms are (a) file placeholder substitution, (b) the existing seed auto-randomization convenience, and (c) merging into the base workflow. Everything else is passthrough.
2. **Every job has a raw escape hatch.** The job record exposes the raw ComfyUI history response verbatim alongside the structured view. A workflow that produces something the dispatcher's typed-artifact view doesn't recognize still captures and still delivers — the structured fields are convenience, not a gate.
3. **State lives in exactly one place.** Redis is the authoritative source for job state. Bento is a projection. S3 is artifact storage. Prometheus is metrics. Never ambiguous which is truth.
4. **The HTTP hot path does the minimum.** Submit → validate → write job record to Redis → write `job_created` event to outbox stream → return `202 Accepted`. File uploads, pod submission, polling, and capture happen on worker goroutines keyed by `job_id`. If a worker dies, the reaper or another worker picks up the record on scheduler tick.
5. **Every failure is an event.** Timeouts, pod upload failures, ComfyUI prompt errors, S3 write failures, and polling deadlines all emit structured events with a typed error kind. Clients and the eval framework can categorize failures programmatically.

## API Reference

All endpoints sit behind the same `X-API-Key` gateway authentication as the rest of the dispatcher's public routes. The dispatcher itself does no authentication.

### POST /v1/jobs

Create a new job. The only way to submit work to the dispatcher.

**Request**: `Content-Type: multipart/form-data`

| Field              | Type          | Required | Notes                                                                 |
|--------------------|---------------|----------|-----------------------------------------------------------------------|
| `workflow`         | string        | yes      | Workflow name, matching a loaded ConfigMap entry.                     |
| `inputs`           | JSON string   | yes      | ComfyUI node-override blob. See *Inputs* below.                       |
| `file`             | file (binary) | 0..N     | Repeatable. Client filename carried via `Content-Disposition`.       |
| `idempotency_key`  | string        | no       | Client-generated UUID. Replay within 24h returns the existing job.   |
| `labels`           | JSON string   | no       | Opaque `{string: string}` map. Propagates to every Bento event.      |
| `deadline_seconds` | int           | no       | Requested active deadline. Server caps at 600s (10 min).             |
| `pin_pod`          | string        | no       | Pod IP or label. Bypasses queue-depth routing. Eval/debug only.      |

> **What to do instead (added for publication).** `pin_pod` was built and ran as described: the
> worker connected to whatever address the caller gave, without checking that it was a pod in the
> workflow's pool. That let any caller with an API key point the dispatcher at an address of their
> choosing. The published dispatcher rejects `pin_pod` with a 400. If you need to pin a job, check
> the value against the pool's registered pods first, as the native output endpoint now does.

**Response** (always `202 Accepted`):

```json
{
  "job_id": "00000000-0000-0000-0000-000000000001",
  "status": "accepted",
  "self": "/v1/jobs/00000000-0000-0000-0000-000000000001",
  "deadline": "2026-04-14T21:15:00Z",
  "created_at": "2026-04-14T21:10:00Z"
}
```

**Error responses**:

- `400 Bad Request` — missing required field, invalid JSON in `inputs` or `labels`, malformed placeholder, multipart parse error.
- `404 Not Found` — unknown `workflow`.
- `409 Conflict` — `idempotency_key` already in use with a *different* payload. Replay with the same payload returns `202` + the existing `job_id`.
- `413 Payload Too Large` — total multipart body exceeds the configured limit (default 64 MiB).
- `503 Service Unavailable` — Redis unreachable, or no pool available for the workflow.

#### Inputs

The `inputs` field is a ComfyUI node-override blob, structurally identical to what the current native API already accepts: `{ "<node_id>": { "<field_name>": <value> } }`. The dispatcher passes this unchanged into `mergeInputs` against the base workflow JSON, so any value shape ComfyUI accepts works here.

**File placeholder substitution.** Any string value in the inputs blob of the form `{"$file": "<client_filename>"}` is replaced, before the workflow is submitted to ComfyUI, with the filename as stored by ComfyUI after the multipart upload completes. Example:

```json
{
  "41": { "image": { "$file": "drawing.png" } },
  "83": { "image": { "$file": "style_ref.png" } },
  "150": { "prompt": "a cyberpunk cityscape" }
}
```

Substitution rules:

- The `$file` name must correspond to the `filename` of a `file` part in the same multipart body. Unmatched names produce `400 Bad Request`.
- ComfyUI's `/upload/image` endpoint renames colliding filenames (`foo.png` → `foo (1).png`). The dispatcher captures the returned name and substitutes that, not the client's original.
- Placeholders can appear at any depth in any value position, not only in image fields. The same file can be referenced from multiple nodes.
- A `file` part whose name is not referenced by any placeholder is still uploaded to the pod and still captured to S3; it is not an error. This supports workflows that read filenames from other sources (e.g., a workflow that enumerates its own input directory).

#### Labels

Opaque key/value map propagated unchanged into every Bento event emitted for the job. The dispatcher never interprets labels. They are intended for:

- Eval framework: `eval_run_id`, `test_case_id`, `checkpoint_sha`, etc.
- Application clients: `session_id`, `request_source`, etc. Labels flow into every event, so treat any user identifier placed in them as personal data.
- Ad-hoc debugging: `debug_tag`, `experiment`, etc.

**Size limit.** The labels map is bounded by its serialized JSON size, not by key count: the serialized `labels` field must be ≤4 KiB. A single key of 3 KiB is fine; 500 keys totaling 4 KiB is fine; one value of 5 KiB is rejected. Excess produces `400 Bad Request` with a message identifying the serialized size. 4 KiB was picked so that labels fit comfortably inside a Redis hash field and inside one Bento event without dominating the payload, while leaving realistic headroom for future eval-framework and replay-harness tagging schemes.

### GET /v1/jobs/{id}

Fetch a job record. Safe to poll at any interval; no cost beyond a single Redis read.

**Response** (`200 OK`):

```json
{
  "job_id": "00000000-0000-0000-0000-000000000001",
  "workflow": "edit-qwen",
  "workflow_sha256": "9f3c7e2a1b4d5f6e8a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f",
  "status": "completed",
  "labels": { "eval_run_id": "run-001", "test_case_id": "case-07" },
  "effective_seed": 91827364501928,
  "inputs": {
    "150": { "prompt": "a cyberpunk cityscape at night" },
    "41":  { "image": "drawing.png" },
    "83":  { "image": "style_ref.png" },
    "159": { "seed": 91827364501928, "steps": 30, "cfg": 4.5 }
  },
  "idempotency_key": "client-uuid-or-null",
  "created_at": "2026-04-14T21:10:00Z",
  "started_at": "2026-04-14T21:10:02Z",
  "completed_at": "2026-04-14T21:10:47Z",
  "deadline": "2026-04-14T21:15:00Z",
  "duration_ms": 45210,
  "pool_name": "qwen-image-edit-bf16",
  "pod_ip": "10.0.0.12",
  "comfyui_prompt_id": "00000000-0000-0000-0000-000000000002",
  "inputs_captured": [
    {
      "client_filename": "drawing.png",
      "stored_filename": "drawing.png",
      "s3_uri": "s3://your-bucket-images/comfyui/jobs/2026/04/14/00000000-.../inputs/drawing.png",
      "bytes": 418320,
      "content_type": "image/png"
    },
    { "client_filename": "style_ref.png", "stored_filename": "style_ref.png", "s3_uri": "...", "bytes": 521099, "content_type": "image/png" }
  ],
  "outputs": [
    {
      "index": 0,
      "node_id": "200",
      "kind": "image",
      "format": "png",
      "fetch_url": "/v1/jobs/00000000-.../outputs/0",
      "s3_uri": "s3://your-bucket-images/comfyui/jobs/2026/04/14/00000000-.../outputs/0-ComfyUI_00001_.png",
      "bytes": 2104556
    }
  ],
  "raw_comfyui_history": { /* verbatim ComfyUI history response; see Escape Hatch */ },
  "error": null
}
```

**Status values**: `accepted | uploading | queued | running | completed | failed | timeout | cancelled` — see *Lifecycle*.

**Error field** (populated when `status` ∈ {`failed`, `timeout`}):

```json
{
  "kind": "pod_upload_failed" | "prompt_submit_failed" | "comfyui_error"
        | "polling_failed" | "timeout" | "cancelled" | "internal",
  "stage": "uploading" | "queued" | "running",
  "message": "human-readable detail",
  "retryable": true | false
}
```

**Top-level fields added in support of replay and provenance** (see *Replay provenance fields* below for details):

- `workflow_sha256` — SHA-256 of the base workflow JSON the dispatcher loaded from the ConfigMap at job submission time. Computed once during workflow load (`fingerprint.Analyze` extended to include the hash) and propagated to the job record and to every event envelope. Stable as long as the ConfigMap hasn't been updated.
- `effective_seed` — the seed that was actually submitted to ComfyUI, *after* the dispatcher's auto-randomization pass (`ensureRandomSeed`). Populated when the workflow's `.meta.json` declares a seed FieldRef in `extra.seed`; absent for workflows with no seed concept. Without this field, seedless client requests silently drift across replays.
- `inputs` — the merged, placeholder-substituted node-override blob as actually submitted to ComfyUI. This is the authoritative record of *what the client asked for*, independent of `raw_comfyui_history`.

**Output artifact kinds**: `image | text | gif | video | audio | latent | json | unknown`. The dispatcher derives `kind` from the ComfyUI node output shape (nodes emit `images`, `gifs`, `text`, etc. under typed lists in the history response). Unknown output shapes land as `kind: "unknown"` with `format: "bin"` and remain fetchable — the dispatcher never drops an artifact it doesn't recognize.

**Escape hatch: `raw_comfyui_history`.** The job record embeds the complete, unmodified ComfyUI history response for the prompt. Structured `outputs` are a view over this raw data — never a replacement. A workflow that produces a new output type surfaces immediately to clients via `raw_comfyui_history`; the structured view catches up later with a dispatcher change, but nothing is blocked waiting. This is the most important single design decision in this doc: **the dispatcher cannot silently drop information the pod produced.**

`404 Not Found` when the job ID is unknown or already reaped.

### GET /v1/jobs/{id}/outputs/{index}

Stream a single output artifact. `index` is the zero-based position in the job's `outputs` array.

- Streamed directly from S3, via the dispatcher, with the artifact's original `Content-Type`.
- Does not route through a pod. Once captured, outputs live in S3; the pod that ran the prompt is irrelevant.
- `404 Not Found` if the job is unknown, not yet `completed`, or `index` is out of range.

### DELETE /v1/jobs/{id}

Request cancellation of a job. Best-effort.

- In state `accepted` or `uploading`: the job transitions to `cancelled` immediately, no pod-side work started.
- In state `queued`: the dispatcher attempts to interrupt the ComfyUI queue via ComfyUI's native cancellation endpoint. See *Open Questions* — exact semantics depend on what ComfyUI supports.
- In state `running`: the dispatcher marks the job `cancelled` in Redis and stops polling. The pod may still complete the prompt server-side; whatever outputs it produces are not captured and not delivered.
- In terminal states: `409 Conflict`.

## Lifecycle

```
        POST /v1/jobs
             │
             v
       +-----------+
       |  accepted  |─────────────── DELETE ───────── cancelled
       +-----+-----+
             │
             v
       +-----------+
       | uploading |─────── upload error ──────────── failed
       +-----+-----+
             │
             v                                         (deadline exceeded
       +-----------+                                    at any non-terminal
       |  queued   |─── submit error ────── failed     state: ──► timeout)
       +-----+-----+
             │
             v
       +-----------+
       |  running  |─── comfyui error ────── failed
       +-----+-----+
             │
             v
       +-----------+
       | completed |
       +-----------+
```

**State transitions and responsibilities:**

| From → To          | Trigger                                      | Emits event        |
|--------------------|----------------------------------------------|--------------------|
| (none) → accepted  | `POST /v1/jobs` validated, record persisted  | `job_created`      |
| accepted → uploading | Worker picks up the job                    | `job_uploading`    |
| uploading → queued | All inputs captured + pushed to pod, ComfyUI accepted prompt | `job_queued`, `job_inputs_captured`, `job_pod_assigned`, `job_submitted` |
| queued → running   | Polling sees status transition               | `job_running`      |
| running → completed | Polling sees `status.completed=true`        | `job_completed`, `job_outputs_captured` |
| any → failed       | Any error emit                               | `job_failed`       |
| any non-terminal → timeout | Deadline exceeded                    | `job_timeout`      |
| accepted/uploading/queued → cancelled | `DELETE /v1/jobs/{id}` | `job_cancelled`    |

Terminal states: `completed`, `failed`, `timeout`, `cancelled`. Non-terminal jobs are in the active deadline set (see *Reaper*) and will be force-failed if the deadline elapses. Terminal jobs have a TTL applied (1h on completed, 24h on failed/timeout/cancelled) after which Redis reaps the record; S3 artifacts survive under their own bucket lifecycle (we used a 90-day expiration rule on the `comfyui/` prefix).

## Redis Data Model

Redis 7.x. The endpoint comes from `REDIS_ENDPOINT` and `REDIS_PORT` (see *Configuration*).

### Job record — `jobs:{job_id}` (hash)

One hash per job. Fields:

| Field                     | Type   | Populated              | Notes                                   |
|---------------------------|--------|------------------------|-----------------------------------------|
| `id`                      | string | always                 | Same as key suffix.                     |
| `workflow`                | string | always                 |                                         |
| `workflow_sha256`         | string | always                 | Hex SHA-256 of base workflow JSON at load time. |
| `status`                  | string | always                 | Current lifecycle state.                |
| `created_at`              | string | always                 | RFC3339 UTC.                            |
| `deadline_at`             | string | always                 | RFC3339 UTC.                            |
| `started_at`              | string | on `uploading`         |                                         |
| `completed_at`            | string | on terminal            |                                         |
| `pool_name`               | string | on `uploading`         |                                         |
| `pod_ip`                  | string | on `uploading`         | Captured once, never rewritten.         |
| `comfyui_prompt_id`       | string | on `queued`            | ComfyUI's own ID.                       |
| `inputs_json`             | string | always                 | JSON; pre-substitution on `accepted`, merged + substituted from `job_submitted` onwards. |
| `effective_seed`          | string | on `uploading`         | Integer serialized as string. Present only when workflow meta declares a seed FieldRef. |
| `labels_json`             | string | always                 | JSON; empty `{}` if none.               |
| `idempotency_key`         | string | if provided            |                                         |
| `pin_pod`                 | string | if provided            |                                         |
| `input_artifacts_json`    | string | on `inputs_captured`   | JSON array of artifact records.         |
| `output_artifacts_json`   | string | on `completed`         | JSON array of artifact records.         |
| `raw_comfyui_history_json`| string | on `completed`         | Verbatim ComfyUI history blob.          |
| `error_json`              | string | on `failed`, `timeout` | JSON `{kind, stage, message, retryable}`|

Complex fields are stored as JSON strings so simple status updates are a single `HSET` without rewriting the whole blob. RedisJSON is not available on every managed Redis offering, so we stay on the standard hash API.

TTL: applied on terminal transition via `EXPIRE`:

- `completed` → 3600 (1 hour)
- `failed`, `timeout`, `cancelled` → 86400 (24 hours)

Non-terminal jobs have no TTL. The reaper's active-deadline set (below) guarantees no non-terminal job lives past its deadline.

### Active deadline set — `jobs:active` (sorted set)

- Score: `deadline_at` as Unix seconds.
- Member: `job_id`.

Added on `POST /v1/jobs`. Removed on any terminal transition. The reaper scans with `ZRANGEBYSCORE jobs:active 0 <now>` on each tick.

### Idempotency keys — `jobs:idempotency:{key}` (string)

- Value: `job_id` of the first job that used this key, plus a SHA-256 of the inputs blob for payload comparison.
- TTL: 86400 (24 hours) from first submit.

Submit logic:

```
SET jobs:idempotency:<key> "<job_id>:<inputs_sha256>" NX EX 86400
  → OK: proceed as a new job
  → nil: fetch existing value, compare sha256
       match:    return 202 + existing job_id
       mismatch: return 409 Conflict
```

### Outbox stream — `jobs:events` (stream)

All Bento events are appended here first, then read by a consumer goroutine and forwarded to the Bento HTTP receiver. This is the transactional outbox pattern: state change + event emit happen in the same Redis pipeline, and the forwarder can fall behind (or the Bento endpoint can be down) without blocking the HTTP hot path.

`XADD jobs:events MAXLEN ~ 100000 * job_id=... event_type=... data=<json>`

- `MAXLEN ~ 100000` is approximate trim — Redis trims lazily to avoid O(N) work on each append. At typical rates that buffer is hours of events; exceeding it in practice indicates an operational problem visible in `dispatcher_outbox_lag_seconds`.
- Consumer group: `bento-forwarder`. Each dispatcher instance reads via `XREADGROUP bento-forwarder <instance-id> COUNT 100 BLOCK 5000 STREAMS jobs:events >` and acks with `XACK` after successful HTTP POST.
- Stuck entries (consumer died mid-forward) are reclaimed via `XAUTOCLAIM` with a 60s idle threshold.

### Reaper leader lock — `dispatcher:reaper:leader` (string)

- Value: dispatcher instance ID.
- TTL: 30s. Refreshed every 10s by the holder.

Dispatcher instances race on `SET dispatcher:reaper:leader <instance_id> NX EX 30`. Whoever wins runs the reaper loop; others sleep and retry every 10s. Non-leader instances never scan the active-deadline set. This keeps the design correct under any future `replicas > 1` dispatcher deployment without coordinating changes. Dispatcher is `replicas: 1` today; the lock is forward-compatible, not actively needed.

## Bento Event Schema

All events share the same envelope. Events were designed to be forwarded from the outbox consumer to an HTTP receiver (Bento, in our setup).

```json
{
  "source": "comfyui-dispatcher",
  "timestamp": "2026-04-14T21:10:00.123456789Z",
  "event_type": "comfyui/job_created",
  "job_id": "00000000-0000-0000-0000-000000000001",
  "workflow": "edit-qwen",
  "workflow_sha256": "9f3c7e2a...",
  "labels": { "eval_run_id": "run-001", "test_case_id": "case-07" },
  "effective_seed": 91827364501928,
  "data": { /* event-type-specific payload */ }
}
```

All events carry `job_id`, `workflow`, `workflow_sha256`, `labels`, and `effective_seed` at the top level so downstream partitioning and filtering in Bento never requires reaching into `data`. Events for a single job share the same `job_id`, `labels`, `workflow_sha256`, and `effective_seed`, making post-hoc stitching and provenance correlation trivial. `effective_seed` is absent (field omitted, not null) for workflows with no seed FieldRef in meta.

**Event types and `data` payloads:**

| `event_type`                   | When                             | `data` fields                                                          |
|-------------------------------|----------------------------------|-----------------------------------------------------------------------|
| `comfyui/job_created`          | After `POST /v1/jobs` validated | `idempotency_key`, `deadline_at`, `pin_pod`, `input_file_count`, `inputs` (pre-substitution) |
| `comfyui/job_uploading`        | Worker picks up job              | `pool_name`, `pod_ip`                                                 |
| `comfyui/job_inputs_captured`  | All inputs written to S3        | `input_artifacts: [{client_filename, stored_filename, s3_uri, bytes, content_type}]` |
| `comfyui/job_pod_assigned`     | Pod chosen                       | `pool_name`, `pod_ip`                                                 |
| `comfyui/job_submitted`        | ComfyUI accepted prompt          | `comfyui_prompt_id`, `inputs` (merged + substituted)                  |
| `comfyui/job_queued`           | Transition to `queued`           | (empty)                                                               |
| `comfyui/job_running`          | Polling observed running         | (empty)                                                               |
| `comfyui/job_outputs_captured` | All outputs written to S3        | `output_artifacts: [{index, node_id, kind, format, s3_uri, bytes}]`  |
| `comfyui/job_completed`        | Transition to `completed`        | `duration_ms`, `poll_count`, `inputs`                                 |
| `comfyui/job_failed`           | Transition to `failed`           | `error: {kind, stage, message, retryable}`, `duration_ms`, `poll_count`, `inputs` |
| `comfyui/job_timeout`          | Reaper force-fails               | `last_known_status`, `deadline_at`, `duration_ms`, `inputs`           |
| `comfyui/job_cancelled`        | Client-initiated cancel          | `cancelled_at_status`, `inputs`                                       |

Events are independent records. Bento (or whatever downstream consumer) stitches by `job_id`. The dispatcher never batches events into a single record; reliable capture in the stream is more important than record-count economy.

> As built, the dispatcher writes every event to `jobs:events` (trimmed at ~100K entries) and the reaper reclaims stale pending entries, but the forwarder goroutine that posts the stream to an HTTP receiver was not built. A consumer can read the stream directly with `XREADGROUP`.

### Replay provenance fields

Three fields on every event envelope exist specifically to make downstream replay and regression attribution possible without fetching the job record:

- **`workflow_sha256`** — lets consumers detect workflow-side changes between capture time and replay time. A changed SHA means the workflow JSON has been edited in the ConfigMap; a replay harness can use this to bucket observed diffs as *expected-due-to-known-change* versus *unexpected-regression* without manual correlation.
- **`effective_seed`** — echoes the seed actually submitted to ComfyUI after the dispatcher's `ensureRandomSeed` pass. Without it, seedless client requests drift uncontrollably across replays. Present when meta declares a seed FieldRef; omitted otherwise.
- **`inputs`** on `job_submitted` and all terminal events — the merged + substituted node-override blob as actually submitted to ComfyUI. A failure event carries `inputs` so replay harnesses can capture failing cases (regression detection across failure modes is a first-class requirement). On events that fire *before* `job_submitted` — i.e., `job_created` or a failure during `uploading` — the `inputs` field carries the pre-substitution blob with `{"$file": "..."}` placeholders still intact, which still expresses what the client asked for.

The rationale for the split: intermediate events (`job_uploading`, `job_queued`, `job_running`, `job_inputs_captured`, `job_pod_assigned`) deliberately do *not* carry `inputs`, because the information is already present on `job_submitted` (earliest post-merge event) and on the terminal event. The split keeps per-stage progress markers small and avoids paying event bloat twice for the same ~1 KiB blob.

## S3 Layout

Single bucket, set by `IMAGES_BUCKET` (for example `your-bucket-images`) and writable by the dispatcher's service account.

Prefix layout:

```
comfyui/jobs/{YYYY}/{MM}/{DD}/{job_id}/
  inputs/
    {stored_filename}                # captured before pod push
  outputs/
    {index}-{comfyui_filename}       # captured after prompt completion
  history.json                       # raw ComfyUI history, optional
```

Put a lifecycle expiration rule on the `comfyui/` prefix (we used 90 days).

Why capture `history.json` separately when it's also embedded in the Redis job record: Redis job records are reaped after 1h / 24h, but `raw_comfyui_history` is the most valuable post-mortem artifact when a workflow behaves unexpectedly. Writing it to S3 gives 90-day retention without bloating Redis. For completed jobs the Redis copy is redundant with S3; we keep both short-term so `GET /v1/jobs/{id}` serves without an S3 round trip.

## Reaper

Single background goroutine per dispatcher instance, gated by the leader lock.

**Loop (15s tick):**

1. Attempt to acquire `dispatcher:reaper:leader`. If not leader, sleep 10s, retry.
2. If leader: refresh lock TTL.
3. `ZRANGEBYSCORE jobs:active 0 <now>` to get expired job IDs.
4. For each expired job:
   - `HGET jobs:{id} status` — if already terminal, just `ZREM` and continue.
   - Otherwise: transition to `timeout`, set `error_json` with `kind: "timeout"`, set `completed_at`, emit `comfyui/job_timeout` to outbox, `ZREM`, apply 24h `EXPIRE`.
5. `XAUTOCLAIM jobs:events bento-forwarder <instance-id> 60000 0 COUNT 100` to reclaim any outbox entries stuck on dead consumers. (The outbox forwarder itself also runs XAUTOCLAIM in its own loop; the reaper does it as a backstop.)

**What the reaper does NOT do:** it does not try to kill running pods, clean up S3, or contact ComfyUI. A `timeout` is a database-side declaration that the dispatcher has given up; the pod may still finish the prompt and have its outputs go uncaptured. That's the correct tradeoff — the dispatcher cannot guarantee pod-side state, only its own view.

**Active deadline:** default 300s (5 min), capped at 600s (10 min) via `deadline_seconds`. Jobs we've observed in practice (text-to-image and single-reference edit) finish in <2min; 300s gives 2.5× headroom and fails obvious hangs loudly. The cap prevents clients from submitting 1-hour jobs and indirectly holding the pod for an unbounded time.

## Configuration

The dispatcher reads its Redis endpoint from the environment. Nothing else about Redis is wired into the dispatcher.

```yaml
- name: REDIS_ENDPOINT
  value: "redis.example.svc"
- name: REDIS_PORT
  value: "6379"          # default
- name: ENABLE_JOBS_API
  value: "true"          # routes are off unless this is "true" and Redis is reachable
- name: IMAGES_BUCKET
  value: "your-bucket-images"
```

Put these in the deployment overlay alongside the other environment values (`gitops/overlays/example`). How the endpoint gets there (a hand-edited overlay, an infrastructure-as-code output rendered into GitOps, a Secret) is the deployer's choice; match whatever already delivers the other dispatcher env values.

**Sizing.** A 100K-entry `jobs:events` stream at ~2 KiB per entry is ~200 MB before job records, idempotency keys and Redis overhead. Under 0.5 GiB of usable memory, eviction starts to bite once the stream fills. Plan for roughly 1.5 GiB in a dev environment and 3 GiB or more for production.

What we ran was sized for development, not production. The dev Redis was a single-node ElastiCache `cache.t3.micro` (about 0.5 GiB usable), which the original called "tight once the outbox stream fills". It planned a move to `cache.t3.small` (1.37 GiB) for dev and named `cache.t3.medium` (3 GiB) as the pre-production target; this record does not say whether the change was made. The cluster stayed single-node, so `POST /v1/jobs` returned `503` during the roughly 30 s node reboot on maintenance events: "acceptable for dev, not for production".

**Availability.** A single-node Redis makes `POST /v1/jobs` return `503` while the node restarts (for example during a managed-service maintenance window). Use a primary plus replica with automatic failover for production.

**Security.** Run Redis with AUTH and TLS in transit, and keep it reachable only from the dispatcher's network. The dispatcher's Redis client sets only the address today (`dispatcher/internal/redis/redis.go`); adding password and TLS options is a small change and should come before using a managed Redis that requires them.

S3 access needs write permission on the images bucket for the dispatcher's service account (IRSA on EKS, Workload Identity elsewhere, or static credentials in a Secret). For an S3-compatible store, the AWS SDK reads `AWS_ENDPOINT_URL`.

## Metrics

Extending the existing `dispatcher_*` convention in `dispatcher/internal/metrics/metrics.go`. All of these exist in the code except the three `dispatcher_outbox_*` metrics, which belong to the unbuilt forwarder:

```
dispatcher_jobs_total{workflow, outcome}            counter
  # outcome ∈ {created, completed, failed, timeout, cancelled}

dispatcher_jobs_active{workflow}                     gauge
  # currently-in-flight jobs by workflow

dispatcher_job_duration_seconds{workflow, outcome}  histogram
  # same bucket set as dispatcher_request_duration_seconds

dispatcher_outbox_events_total{event_type, outcome} counter
  # outcome ∈ {appended, sent, failed}

dispatcher_outbox_pending                            gauge
  # XLEN of jobs:events at last sample

dispatcher_outbox_lag_seconds                        gauge
  # now - timestamp of oldest unacked event

dispatcher_s3_operations_total{direction, outcome}  counter
  # direction ∈ {input_put, output_put, output_get, history_put}

dispatcher_redis_operations_total{op, outcome}      counter
  # op ∈ {hset, hget, xadd, xreadgroup, zadd, zrange, ...}

dispatcher_reaper_runs_total{outcome}                counter
  # outcome ∈ {led, not_leader, error}

dispatcher_reaper_jobs_timed_out_total               counter
```

**Alert candidates:**

- (Once a forwarder exists) `dispatcher_outbox_lag_seconds > 60` for 5 minutes → the forwarder is stuck, events are backing up; `dispatcher_outbox_pending > 50000` → within an order of magnitude of the trim threshold.
- `rate(dispatcher_redis_operations_total{outcome="failed"}[5m]) > 0.1` → Redis health degraded.
- `dispatcher_reaper_runs_total{outcome="led"} == 0` for 5 minutes → nobody is reaping. (This fires if leader lock contention goes wrong or all instances die.)

## Migration Plan

Three-phase migration, each independently deployable and rollback-safe. Phases 1 and 2 shipped; Phase 3 did not, so the legacy `/workflows/*` and OpenAI endpoints still run outside the Job machinery. (Later phases that moved a specific client onto `/v1/jobs` and retired the legacy endpoints are omitted.)

### Phase 1 — Land the infrastructure

- Provision Redis and render `REDIS_ENDPOINT` / `REDIS_PORT` into the dispatcher Deployment.
- Deploy a dispatcher build that **reads** Redis config but **does not yet serve `/v1/jobs`**. Health-check the Redis connection at startup and expose a `dispatcher_redis_connected` gauge. No behavioral change for existing clients.

*Ship gate:* Redis connectivity gauge is 1 in prod for 24h.

### Phase 2 — Ship the API behind a feature gate

- Implement `/v1/jobs`, `/v1/jobs/{id}`, `/v1/jobs/{id}/outputs/{index}`, `/v1/jobs/{id}/cancel` routes.
- Implement the outbox consumer goroutine.
- Implement the reaper.
- Gate the new routes behind an env var (e.g., `ENABLE_JOBS_API=true`). Off in prod initially; on in dev.
- Write integration tests against the dev dispatcher using the smoke-test workflow. Run them from the `evals/` harness.

*Ship gate:* the `evals/` harness can create, poll, and fetch a job end-to-end with input and output capture visible in S3 and the events stream.

### Phase 3 — Migrate legacy endpoints to the Job machinery

- Rewrite `/workflows/{name}/prompt`, `/workflows/{name}/upload`, `/workflows/{name}/history/{prompt_id}`, `/workflows/{name}/output/{filename}` as thin adapters that internally create and operate on a Job.
- Rewrite `/v1/images/generations` and `/v1/images/edits` similarly.
- After this phase, all dispatcher traffic (legacy or not) flows through the Job machinery, so event capture becomes automatic for existing clients without them changing code.
- Enable `ENABLE_JOBS_API=true` in prod.

*Ship gate:* one week of production traffic with `dispatcher_jobs_total` matching `dispatcher_requests_total` rate, no increase in `dispatcher_backend_errors_total`, zero silent datapipe drops.

## Schema Evolution Policy

Bento event schemas and the `GET /v1/jobs/{id}` response evolve additively. The rules:

1. **Adding fields is always allowed.** New top-level fields on the event envelope, new fields inside `data`, new fields on the job record — all non-breaking.
2. **Consumers must ignore unknown fields.** Any consumer that breaks on the presence of a new field is a consumer bug, not a dispatcher bug.
3. **Renaming or removing fields is breaking.** The dispatcher will not do this within a given `event_type` or resource representation.
4. **Event type names are stable.** `comfyui/job_completed` means what it means. A breaking redesign of an event's meaning introduces a new `event_type`, not a mutation of the existing one.
5. **Fields may transition from absent to always-present.** A field that was documented as optional may later become required. This is treated as additive (consumers who read it unconditionally always got a value; consumers who handled absence still work).

No version suffixes on event types (`job_completed/v2`). The additive rule is enforced by contract, not by URL path. If a truly breaking change becomes necessary — removing semantics, redefining units — that is the moment to introduce a new endpoint version (e.g., `/v2/jobs`), not a field-level version.

## Open Questions

- **ComfyUI cancellation.** ComfyUI's `/queue` endpoint accepts a `POST` with `{"delete": ["<prompt_id>"]}` to remove queued prompts, and `/interrupt` to stop a currently-running one. Behavior on `/interrupt` mid-execution is not well documented — it may cancel cleanly, may leave partial state, may not kill the Python thread at all. Need to verify before committing to the `DELETE /v1/jobs/{id}` semantics for `running` jobs. If interrupt is unreliable, the cancelled-running semantic becomes "dispatcher marks cancelled, pod keeps running, outputs go uncaptured" (already described above as the fallback).

- **Model content hashing.** `workflow_sha256` lands in Phase 2 as the minimum viable provenance field. Full content-identity coverage also wants SHAs for the checkpoint file and every referenced LoRA. The dispatcher does not have access to the model bytes (only the pool pods mount the shared `comfyui-models` volume), so this requires coordination with the model-downloader to compute SHAs at download/registration time and persist them as sidecar metadata the dispatcher can read. Tracked as a separate design against whichever project owns the downloader. The workflow SHA alone addresses the most common regression-attribution case (workflow edits); model SHAs address the rarer but still real case of model-side updates landing on the shared volume.

- **Base workflow archival for replay harnesses.** Replay consumers need the base workflow JSON corresponding to a given `workflow_sha256` to merge inputs locally. In v1 this is the consumer's responsibility: the replay harness archives the workflow JSON at capture time (reading it from the ConfigMap, the gitops repo, or out-of-band). If multiple consumers end up needing dispatcher-side access to historical workflow bytes, revisit with a content-addressed `GET /v1/workflows/sha/{hash}` endpoint backed by S3 archival. Out of scope for v1.

- **SSE / WebSocket progress stream.** A future `GET /v1/jobs/{id}/events` that streams Bento-shaped events as they happen would eliminate polling for clients that want real-time progress (the platform dashboard in particular). Not needed for v1. Design note: the outbox stream already has the data, so this would be a thin read-side projection.

- **Content-hashed input dedup.** If the eval framework starts submitting hundreds of prompts against the same reference images, re-uploading the same bytes to S3 each time is wasteful. A `POST /v1/inputs` endpoint that returns a content hash, and a `{"$input": "<hash>"}` placeholder variant on submit, would address this. Defer until eval usage data shows it's actually a problem.

- **Redis AUTH and TLS.** The client sets only the address. Add `REDIS_PASSWORD` and `REDIS_TLS` options before pointing the dispatcher at a Redis that requires them.

- **Maximum upload size.** The API spec lists 64 MiB default. Typical reference images and sketches are well under this. Arbitrary content types (audio, video inputs in some future workflow) might push it. Revisit when we have a workflow that wants it.

- **Idempotency key semantics on failure.** If a job created with idempotency key K fails, should a retry with the same K re-run or return the failed job? Current spec returns the failed job. Alternative: expire the idempotency binding when the job terminates in a non-retryable error, so clients can retry. Defer to eval-framework feedback.

- **Dispatcher replicas > 1.** The leader-lock design makes this safe at the reaper level, and the outbox stream's consumer group makes it safe at the forwarder level. Not tested. Not needed today. Worth a `kubectl scale deployment/comfyui-dispatcher --replicas=2` soak in dev once Phase 2 ships, just to confirm the design holds.

## References

- [002-dispatcher-architecture.md](002-dispatcher-architecture.md) — original dispatcher design.
- [003-openai-image-api-adapter.md](003-openai-image-api-adapter.md) — OpenAI adapter, to be rewritten over Jobs.
- [004-next-gen-dispatcher.md](004-next-gen-dispatcher.md) — pool management, workflow fingerprinting, queue-depth routing (all inherited unchanged).
- `dispatcher/internal/handler/handler.go` — current native endpoints being replaced.
- `dispatcher/internal/datapipe/` — current event pipeline being replaced.
- `dispatcher/internal/router/podregistry.go` — pod selection, reused by Jobs.
- `dispatcher/internal/fingerprint/` — existing workflow analysis, to be extended with `Sha256` field on `WorkflowManifest`.
- The `evals/` harness design notes, whose data-capture asks informed the `workflow_sha256`, `effective_seed`, and `inputs`-on-events additions.
