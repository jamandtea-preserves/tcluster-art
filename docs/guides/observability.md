# Observability & Data Pipeline

This guide covers the telemetry produced by the ComfyUI dispatcher: what data goes where, how to access it, and how to troubleshoot.

On the reference cluster (tcluster), metrics, traces and logs go to a Grafana Cloud stack through Grafana Alloy, and job events go to S3 through Bento. The Bento consumer is part of tcluster's [event pipeline](https://github.com/jamandtea-preserves/tcluster/blob/main/docs/guides/14-event-pipeline.md), not this repository. Every one of those is a choice: any Prometheus-compatible scraper, OTLP collector and log shipper will do. The bucket names, endpoints and Grafana URL below are placeholders; see [deploying.md](../deploying.md) for where to set yours.

## Overview

The dispatcher emits five signal types, each flowing to a different destination:

| Signal | Transport | Destination (reference setup) | Access |
|--------|-----------|-------------|--------|
| Metrics | Prometheus scrape | Prometheus / Grafana Cloud Mimir | `https://<stack>.grafana.net` or your Prometheus UI |
| Traces | OTLP HTTP | Grafana Cloud Tempo (any OTLP backend) | `https://<stack>.grafana.net` |
| Logs | stdout (collected by a node agent) | Grafana Cloud Loki (any log store) | `https://<stack>.grafana.net` |
| Events | Redis stream → stream consumer (Bento) | S3 (`your-bucket-events`) | DuckDB |
| Artifacts | S3 PutObject | S3 (`your-bucket-images`) | `aws s3` / presigned URLs |

### Signal Flow

```
ComfyUI Dispatcher Pod (comfyui namespace)
│
├─ Prometheus Metrics (/metrics on :8080)
│  └─ Scraper (e.g. Alloy) ──scrape 15s──→ Prometheus / Mimir
│
├─ OTEL Traces
│  └─ OTLP receiver :4318 ──export──→ Tempo (or any trace backend)
│
├─ Structured Logs (JSON stdout)
│  └─ Node log agent (e.g. Alloy DaemonSet) ──ship──→ Loki
│
└─ Job System (decision record 010)
   ├─ Job State ──→ Redis
   ├─ Events ──XADD──→ Redis stream "jobs:events" ──consumer (Bento)──→ S3
   └─ Artifacts ──PutObject──→ S3 (inputs, outputs, history.json)
```

## Prometheus Metrics

The dispatcher exposes metrics at `GET /metrics`, organized into three groups.

### Pool & Pod Metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `dispatcher_requests_total` | Counter | `pool`, `workflow`, `method`, `status` | HTTP requests by endpoint and status code |
| `dispatcher_request_duration_seconds` | Histogram | `pool`, `workflow` | Request latency (buckets: 1, 2.5, 5, 10, 15, 30, 60, 120, 300s) |
| `dispatcher_pool_info` | Gauge | `pool`, `vram_source`, `policy`, `pool_class` | Pool metadata (value always 1) |
| `dispatcher_pool_declared_peak_vram_mib` | Gauge | `pool` | Declared peak VRAM (MiB) per pool |
| `dispatcher_pool_queue_depth` | Gauge | `pool`, `pod` | Running + pending items per pod (polled every ~10s) |
| `dispatcher_pool_pods_total` | Gauge | `pool`, `state` | Pod count by health state (`healthy` / `unhealthy`) |
| `dispatcher_backend_errors_total` | Counter | `pool`, `stage` | Errors talking to ComfyUI pods |
| `dispatcher_warmup_total` | Counter | `pool`, `outcome` | Warmup attempts on new pods (success or failure) |
| `dispatcher_workflow_missing_vram_annotation_total` | Counter | `workflow` | Workflows loaded without `resources.peak_vram_mib` (excluded from pools) |

### Job Metrics (decision record 010)

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `dispatcher_jobs_total` | Counter | `workflow`, `outcome` | Jobs by workflow and terminal outcome (`created`, `completed`, `failed`, `timeout`, `cancelled`) |
| `dispatcher_jobs_active` | Gauge | `workflow` | Currently in-flight (non-terminal) jobs |
| `dispatcher_job_duration_seconds` | Histogram | `workflow`, `outcome` | End-to-end job duration (same buckets as request latency) |
| `dispatcher_redis_connected` | Gauge | | Redis connection health (1=connected, 0=disconnected) |

### Data Pipeline Metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `dispatcher_s3_operations_total` | Counter | `direction`, `outcome` | S3 put/get for job artifacts |
| `dispatcher_redis_operations_total` | Counter | `op`, `outcome` | Redis commands by operation |
| `dispatcher_reaper_runs_total` | Counter | `outcome` | Reaper loop iterations (`led`, `not_leader`) |
| `dispatcher_reaper_jobs_timed_out_total` | Counter | | Jobs force-failed by the deadline reaper |

### How Scraping Works

```
ServiceMonitor (comfyui ns)
  → the Prometheus Operator (or Alloy) discovers it
  → scrapes GET /metrics every 15s
  → stores or remote-writes the series
```

The ServiceMonitor at `gitops/production/dispatcher/servicemonitor.yaml` selects the dispatcher Service by label `comfyui.jamandtea.net/type: dispatcher`. It needs the Prometheus Operator CRDs; drop it if you don't run them.

### Example PromQL Queries

```promql
# Job rate by workflow
sum by (workflow) (rate(dispatcher_jobs_total{outcome="created"}[5m]))

# Active in-flight jobs
dispatcher_jobs_active

# Job latency P95 by workflow
histogram_quantile(0.95, sum by (le, workflow) (rate(dispatcher_job_duration_seconds_bucket[5m])))

# Redis health
dispatcher_redis_connected

# Current queue depth across all pods
sum by (pool) (dispatcher_pool_queue_depth)

# Error rate by stage
sum by (stage) (rate(dispatcher_backend_errors_total[1m]))

# Failed warmups
sum by (pool) (increase(dispatcher_warmup_total{outcome="failure"}[1h]))
```

To compare declared VRAM with actual use, plot `dispatcher_pool_declared_peak_vram_mib` next to the NVIDIA DCGM exporter's `DCGM_FI_DEV_FB_USED` for the pool's pods.

### Viewing in Grafana

1. Go to `https://<stack>.grafana.net` (or your Grafana)
2. Explore > select your Prometheus/Mimir datasource
3. Enter a PromQL query (e.g., `dispatcher_jobs_active`)
4. Metrics appear with ~15s lag from the scrape interval

No dispatcher dashboard is included here or in tcluster's published dashboards; build your own from the metrics above.

## Distributed Tracing (OTEL)

The dispatcher creates OpenTelemetry spans for request-handling operations.

### Instrumented Operations

| Span Name | Created In | Key Attributes |
|-----------|------------|----------------|
| `submitPrompt` | `handler.go` | `comfyui.workflow`, `comfyui.wait` |
| `getOutput` | `handler.go` | `comfyui.workflow`, `comfyui.filename`, `comfyui.pin_pod` |
| `generateImage` | `openai_handlers.go` | `comfyui.model`, `comfyui.n` |
| `editImage` | `openai_handlers.go` | `comfyui.model`, `comfyui.n` |

All outbound HTTP calls to ComfyUI pods are also instrumented via the `otelhttp` transport wrapper. Tracing is off unless `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set.

### Finding Traces

1. Open your trace backend (e.g. Grafana Explore > Tempo)
2. Search by service name: `comfyui-dispatcher`
3. Click a trace to see the full span tree with timing

## Structured Logs

The dispatcher writes JSON-structured logs to stdout via `slog.JSONHandler`. Any node-level log agent picks them up; on the reference cluster an Alloy DaemonSet ships all pod stdout/stderr to Loki.

### Querying in Loki

```logql
# All dispatcher logs
{namespace="comfyui", container="dispatcher"}

# Errors only
{namespace="comfyui", container="dispatcher"} | json | level="ERROR"

# Logs for a specific job
{namespace="comfyui", container="dispatcher"} | json | job_id="00000000-0000-0000-0000-000000000001"

# Job worker activity
{namespace="comfyui", container="dispatcher"} | json | msg=~"jobworker.*"
```

### Key Log Fields

| Field | Example | Appears When |
|-------|---------|--------------|
| `msg` | `"jobworker: job completed"` | Always |
| `level` | `"INFO"`, `"ERROR"` | Always |
| `job_id` | `"00000000-0000-0000-0000-000000000001"` | Job worker operations |
| `workflow` | `"t2i-qwen"` | Prompt/image operations |
| `prompt_id` | `"00000000-0000-0000-0000-000000000002"` | After prompt queued |
| `duration_ms` | `5284` | Job completion |
| `error` | `"connection refused"` | On failures |

## Data Pipeline: Jobs, Events, and Artifacts

All dispatcher traffic (native, OpenAI, and `/v1/jobs` endpoints) flows through the job system when `ENABLE_JOBS_API=true`. This gives a structured record of every request.

### Architecture

```
HTTP Request (any endpoint)
  │
  │ Handler creates a Job via submitAndWaitJob
  ▼
Redis
  ├─ Job record (hash): jobs:{job_id}
  ├─ Active deadline set: jobs:active (sorted set)
  └─ Event outbox stream: jobs:events
  │
  ├─ Job Worker (4 goroutines)
  │   1. Upload files to ComfyUI pod
  │   2. Capture inputs to S3
  │   3. Substitute $file placeholders
  │   4. Merge inputs + ensure random seed
  │   5. Queue prompt on ComfyUI
  │   6. Poll history every 250ms
  │   7. Capture outputs to S3
  │   8. Write history.json to S3
  │
  └─ Reaper (1 goroutine, leader-locked)
      15s tick, force-fails jobs past deadline

Stream consumer (separate service; Bento on the reference cluster)
  └─ redis_streams consumer → reads jobs:events → batches → writes NDJSON to S3
```

The consumer is not part of this repository. Without one, events still accumulate in the `jobs:events` stream (trim it), and jobs work normally.

### Event Types

Every state transition emits a structured event to the Redis stream `jobs:events`. The reference consumer reads it with a consumer group and writes batched NDJSON to S3. All events share a common envelope:

```json
{
  "source": "comfyui-dispatcher",
  "timestamp": "2026-06-01T12:00:00.000Z",
  "event_type": "comfyui/job_created",
  "job_id": "00000000-0000-0000-0000-000000000001",
  "workflow": "edit-qwen",
  "workflow_sha256": "<sha256>",
  "labels": {},
  "effective_seed": 1234567890,
  "data": { /* event-specific payload */ }
}
```

| Event Type | When | `data` payload |
|------------|------|----------------|
| `comfyui/job_created` | POST /v1/jobs accepted | |
| `comfyui/job_uploading` | Worker picks up job | |
| `comfyui/job_pod_assigned` | Pod selected | `pod_ip`, `pool_name` |
| `comfyui/job_inputs_captured` | Inputs uploaded to S3 | `input_artifacts: [{client_filename, stored_filename, s3_uri, bytes, content_type}]` |
| `comfyui/job_submitted` | ComfyUI accepted prompt | `comfyui_prompt_id`, `inputs` (merged node overrides) |
| `comfyui/job_queued` | Transition to queued | |
| `comfyui/job_running` | Poll detected running | |
| `comfyui/job_outputs_captured` | Outputs uploaded to S3 | `output_artifacts: [{index, node_id, kind, format, s3_uri, bytes}]` |
| `comfyui/job_completed` | Terminal: success | |
| `comfyui/job_failed` | Terminal: error | `error: {kind, stage, message, retryable}` |
| `comfyui/job_timeout` | Terminal: deadline exceeded | |
| `comfyui/job_cancelled` | Terminal: client cancelled | |

Client-supplied `labels` are copied into every event. If your clients put user or session identifiers there, treat the events bucket as holding personal data.

### S3 Artifact Layout

**Job artifacts** (inputs, outputs, history):
```
s3://your-bucket-images/
  comfyui/jobs/{YYYY}/{MM}/{DD}/{job_id}/
    inputs/{stored_filename}          # uploaded files (images, etc.)
    outputs/{index}-{comfyui_filename} # generated outputs
    history.json                       # raw ComfyUI history response
```

Set a lifecycle rule on the `comfyui/` prefix (we used 90-day expiration). Redis job records are reaped much sooner (1h for completed, 24h for failed/timeout/cancelled), so S3 is the longer-lived record.

**Events** (via the stream consumer):
```
s3://your-bucket-events/
  comfyui-dispatcher/{YYYY}/{MM}/{DD}/{uuid}.ndjson
```

### Finding Uploaded Images from Events

The `job_inputs_captured` event carries full S3 URIs for every uploaded file:

```json
{
  "event_type": "comfyui/job_inputs_captured",
  "job_id": "00000000-0000-0000-0000-000000000001",
  "data": {
    "input_artifacts": [
      {
        "client_filename": "photo.png",
        "stored_filename": "photo.png",
        "s3_uri": "s3://your-bucket-images/comfyui/jobs/2026/06/01/00000000-0000-0000-0000-000000000001/inputs/photo.png",
        "bytes": 113924,
        "content_type": "image/png"
      }
    ]
  }
}
```

Similarly, `job_outputs_captured` carries S3 URIs for all generated outputs.

### Querying Events with DuckDB

```sql
-- List one day's jobs with captured outputs
SELECT
  job_id,
  workflow,
  effective_seed,
  data.output_artifacts
FROM read_ndjson_auto('s3://your-bucket-events/comfyui-dispatcher/2026/06/01/*.ndjson')
WHERE event_type = 'comfyui/job_outputs_captured';

-- Find all uploaded images for edit workflows
SELECT
  job_id,
  workflow,
  data.input_artifacts
FROM read_ndjson_auto('s3://your-bucket-events/comfyui-dispatcher/2026/06/**/*.ndjson')
WHERE event_type = 'comfyui/job_inputs_captured'
  AND json_array_length(data.input_artifacts) > 0;

-- Average job latency by workflow
SELECT
  workflow,
  count(*) as count,
  avg(data.duration_ms) as avg_ms,
  max(data.duration_ms) as max_ms
FROM read_ndjson_auto('s3://your-bucket-events/comfyui-dispatcher/2026/06/**/*.ndjson')
WHERE event_type = 'comfyui/job_completed'
GROUP BY workflow;

-- Stitch one job's lifecycle from events
SELECT
  job_id,
  event_type,
  timestamp,
  data
FROM read_ndjson_auto('s3://your-bucket-events/comfyui-dispatcher/2026/06/01/*.ndjson')
WHERE job_id = '00000000-0000-0000-0000-000000000001'
ORDER BY timestamp;
```

### AWS Credentials

On EKS, the dispatcher's ServiceAccount carries an IRSA annotation that maps to an IAM role with S3 access to the images bucket:

```
ServiceAccount (comfyui-dispatcher)
  → eks.amazonaws.com/role-arn: arn:aws:iam::<ACCOUNT_ID>:role/<cluster>-comfyui-dispatcher
  → Policy: s3:GetObject + s3:PutObject + s3:DeleteObject + s3:ListBucket
    on your-bucket-images
```

Elsewhere, use your platform's workload identity, or static credentials from a Secret. The AWS SDK reads the standard `AWS_*` environment variables, including `AWS_ENDPOINT_URL` for an S3-compatible store (untested).

## Configuration Reference

| Env Var | Default | Description |
|---------|---------|-------------|
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | (none) | OTLP HTTP endpoint for traces; tracing is off if unset |
| `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` | (none) | OTLP protocol (`http/protobuf`) |
| `OTEL_SERVICE_NAME` | (none) | Service name for traces (`comfyui-dispatcher`) |
| `IMAGES_BUCKET` | (none) | S3 bucket for job artifacts |
| `AWS_REGION` | (none) | AWS region for the S3 client |
| `REDIS_ENDPOINT` | (none) | Redis host for job state (e.g. `redis.example.svc`) |
| `REDIS_PORT` | `6379` | Redis port |
| `ENABLE_JOBS_API` | `false` | Feature gate: `true` enables `/v1/jobs` and routes legacy traffic through the job system |

Metrics are always enabled (no env var toggle): the `/metrics` endpoint is built into the dispatcher. See [deploying.md](../deploying.md) for the full list of knobs and where they live in the overlay.

## Verification

The examples assume the dispatcher is reachable at `https://comfyui.example.com` behind an API-key gateway.

### Check Jobs API is Active

```bash
curl -s -H "X-API-Key: $API_KEY" https://comfyui.example.com/healthz
# {"redis":"ok","status":"ok"}

curl -s -H "X-API-Key: $API_KEY" https://comfyui.example.com/metrics | grep redis_connected
# dispatcher_redis_connected 1
```

### Submit a Job and Verify Capture

```bash
# Submit
JOB_ID=$(curl -s -X POST -H "X-API-Key: $API_KEY" \
  -F 'workflow=t2i-qwen' \
  -F 'inputs={"5":{"text":"test"}}' \
  https://comfyui.example.com/v1/jobs | jq -r .job_id)

# Poll
curl -s -H "X-API-Key: $API_KEY" \
  https://comfyui.example.com/v1/jobs/$JOB_ID | jq .status

# Fetch output
curl -s -H "X-API-Key: $API_KEY" \
  https://comfyui.example.com/v1/jobs/$JOB_ID/outputs/0 -o output.png
```

### Verify S3 Artifacts

```bash
aws s3 ls "s3://your-bucket-images/comfyui/jobs/$(date +%Y/%m/%d)/" --recursive
```

### Verify Events

```bash
# Wait for the consumer's batch flush (~30s for the reference config), then:
aws s3 ls "s3://your-bucket-events/comfyui-dispatcher/$(date +%Y/%m/%d)/" | tail -5
```

## Troubleshooting

### Redis Disconnected (`dispatcher_redis_connected = 0`)

```bash
# Check the Redis endpoint is reachable from the pod
kubectl exec -n comfyui deploy/comfyui-dispatcher -- \
  sh -c 'echo PING | nc -w2 $REDIS_ENDPOINT $REDIS_PORT'

# Check the REDIS_* env vars are set correctly
kubectl get deploy -n comfyui comfyui-dispatcher \
  -o jsonpath='{.spec.template.spec.containers[0].env}' | jq '.[] | select(.name | startswith("REDIS"))'
```

The dispatcher connects with an address only (no password, no TLS). Use a Redis that is reachable only from inside the cluster network.

### Jobs Stuck in Non-Terminal State

The reaper should catch these within the deadline (default 5 min). If jobs stay stuck:

```bash
# Check the reaper is running as leader:
# dispatcher_reaper_runs_total{outcome="led"} should be incrementing

# Check for reaper errors in logs
kubectl logs -n comfyui deploy/comfyui-dispatcher | grep reaper
```

### Images Not Uploading to S3

```bash
# Check the workload identity annotation (IRSA on EKS)
kubectl get sa -n comfyui comfyui-dispatcher -o yaml | grep eks.amazonaws.com

# Check for S3 permission errors
kubectl logs -n comfyui deploy/comfyui-dispatcher | grep "403\|AccessDenied"
```

## Key Files

| File | Purpose |
|------|---------|
| `dispatcher/internal/metrics/metrics.go` | All Prometheus metric definitions |
| `dispatcher/internal/tracing/tracing.go` | OTEL tracer provider initialization |
| `dispatcher/internal/jobs/` | Job types, state machine, Redis store, event envelope |
| `dispatcher/internal/jobworker/worker.go` | Job execution lifecycle (upload, submit, poll, capture) |
| `dispatcher/internal/reaper/reaper.go` | Leader-locked deadline enforcement |
| `dispatcher/internal/redis/redis.go` | Redis client wrapper + health check |
| `dispatcher/internal/handler/handler.go` | HTTP handlers + submitAndWaitJob adapter |
| `dispatcher/internal/handler/jobs.go` | /v1/jobs endpoint handlers |
| `gitops/production/dispatcher/deployment.yaml` | Env vars (Redis, OTel, S3, feature gate) |
| `gitops/production/dispatcher/servicemonitor.yaml` | Prometheus scrape config |
