# Observability Design: Metrics and Traces for the Dispatcher and Platform Service

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Phase 1 landed (dispatcher metrics, ServiceMonitor, OpenTelemetry tracing, S3 image capture). Phases 1.5, 2 and 3 were not built, and the Bento event sender was later removed in favour of the Jobs API events stream.

## Overview

This document describes the plan to instrument the ComfyUI platform to report
metrics into a Grafana Cloud stack (`<stack>.grafana.net`) via the
in-cluster Grafana Alloy pipeline. Any Prometheus-compatible backend works the same way.

### Goals

- Track production inference latency, queue depth, and error rates per pool and
  workflow
- Monitor GPU utilization and VRAM usage on ComfyUI pods
- Expose platform-service operational metrics (workspace management, API
  latency)
- Enable alerting on queue buildup, pod failures, and degraded performance
- Build Grafana dashboards for operational visibility

### Non-Goals

- Per-node workflow profiling (development-time concern, not production)
- Training job metrics beyond what MLflow already provides

## Current State

### Telemetry Pipeline

All telemetry flows through Grafana Alloy (deployed in the `grafana` namespace):

```
App  →  alloy-otlp-receiver.grafana.svc:4318  →  Grafana Cloud (Mimir/Loki/Tempo)
```

Four Alloy instances handle different signal types:

| Instance         | Role                                        |
|------------------|---------------------------------------------|
| `alloy-receiver` | OTLP receiver for app-pushed metrics/traces |
| `alloy-metrics`  | Scrapes Prometheus ServiceMonitors          |
| `alloy-logs`     | DaemonSet, auto-collects pod stdout/stderr  |
| `alloy-singleton`| Cluster events                              |

**Logs are already collected automatically** — Alloy's DaemonSet captures all
pod stdout/stderr with no configuration needed.

### Existing Instrumentation

| Component          | Language | Metrics Today                         | Deployment           |
|--------------------|----------|---------------------------------------|----------------------|
| **Dispatcher**     | Go       | Prometheus `/metrics` (3 metric families) | Static (gitops)   |
| **Platform-service** | Go     | None (basic `slog` logging only)      | Static (gitops)      |
| **ComfyUI container** | Python | None                                | Dynamic (dispatcher creates pools, platform creates dev workspaces) |
| **Trainer**        | Python   | MLflow (loss, params, artifacts)      | Argo Workflows       |
| **Downloader**     | Python   | None (progress logs only)             | Argo Workflows       |

### Dispatcher Metrics (existing)

The dispatcher already exposes three Prometheus metric families at `GET /metrics`:

```
dispatcher_requests_total{pool, workflow, method, status}    # Counter
dispatcher_request_duration_seconds{pool, workflow}          # Histogram (DefBuckets)
dispatcher_pool_info{pool, gpu_tier, policy}                 # Gauge (always 1)
```

The dispatcher also **internally tracks** per-pod state that is not yet exposed
as metrics:

- `PodState.QueueSize` (running + pending) — polled every 10s via ComfyUI
  `/queue` endpoint
- `PodState.Healthy` (bool) — set false when `/queue` poll fails
- `PodState.LastPoll` (timestamp) — freshness of queue data
- Pod count per pool (from DNS resolution of headless Services)

This internal state is accessible via `PodRegistry.Pods()` (returns
`[]PodState` snapshot) but is not published to Prometheus.

### ComfyUI Native API Endpoints

Vanilla ComfyUI exposes several endpoints the dispatcher already uses:

| Endpoint              | Data Available                              | Currently Used By    |
|-----------------------|---------------------------------------------|----------------------|
| `GET /queue`          | `queue_running[]`, `queue_pending[]` counts  | Dispatcher (10s poll)|
| `GET /system_stats`   | GPU VRAM free/total, device info, versions   | K8s readiness probe  |
| `GET /history/{id}`   | Execution status, output metadata, messages  | Dispatcher (results) |
| `POST /prompt`        | Returns `prompt_id`, queue position          | Dispatcher (submit)  |

## Options Evaluated

### A. Dispatcher Metrics Enhancement

Expose the dispatcher's existing internal state as Prometheus metrics. No new
dependencies (already has `prometheus/client_golang`). No changes to ComfyUI
container.

**New metrics to add:**

| Metric                                    | Type      | Labels          | Source                          |
|-------------------------------------------|-----------|-----------------|---------------------------------|
| `dispatcher_pool_queue_depth`             | Gauge     | `pool`, `pod`   | `PodState.QueueSize`            |
| `dispatcher_pool_pods_total`              | Gauge     | `pool`, `state` | Count of healthy/unhealthy pods |
| `dispatcher_backend_errors_total`         | Counter   | `pool`, `stage` | ComfyUI request failures        |

Additionally, the existing `dispatcher_request_duration_seconds` histogram
should use workflow-appropriate buckets (ComfyUI inference takes 5-60s+, not
sub-second like typical HTTP):

```go
Buckets: []float64{1, 2.5, 5, 10, 15, 30, 60, 120, 300}
```

**Effort:** Low — pure Go changes in `internal/metrics/` and
`internal/router/podregistry.go`.

### B. ComfyUI-api-tools Plugin

[brantje/ComfyUI-api-tools](https://github.com/brantje/ComfyUI-api-tools)
adds a Prometheus `/api-tools/v1/metrics` endpoint exposing:

- `comfyui_uptime_seconds`
- `comfyui_memory_usage_bytes`, `comfyui_cpu_usage_percent`
- `comfyui_gpu_utilization_percent`, `comfyui_gpu_temperature_celsius`
- `comfyui_gpu_vram_used_bytes`, `comfyui_gpu_vram_total_bytes`

**Pros:** One-line install (add to `custom-nodes.txt`). Standard Prometheus
format. Per-pod GPU metrics without a cluster-level agent.

**Cons:** Infrastructure metrics only — no workflow execution time, no
per-request latency, no queue timing. Overlaps with what DCGM Exporter would
provide. Unclear maintenance status. Adds an HTTP endpoint to production pods
that should be firewalled.

### C. ComfyUI_ProfilerX Plugin

[ryanontheinside/ComfyUI_ProfilerX](https://github.com/ryanontheinside/ComfyUI_ProfilerX)
hooks ComfyUI's `ProgressHandler` API to track per-node execution time, VRAM
deltas, and cache efficiency. Exposes data at `/profilerx/stats` (JSON).

**Pros:** Deep execution-level profiling. Uses official ComfyUI API (stable
across upgrades). Background operation with no workflow changes.

**Cons:** Not Prometheus-formatted — would need an adapter. Designed for
interactive development, not production scraping. Stores history in local JSON
files. Unknown overhead in production.

### D. PyTorch-Level OTEL Instrumentation

Custom Python wrapper using `torch.cuda.utilization()`,
`torch.cuda.mem_get_info()` via OpenTelemetry SDK observable gauge callbacks.
Push metrics to `alloy-otlp-receiver.grafana.svc:4318`.

**Pros:** Fine-grained control. Can instrument inference steps directly.

**Cons:** Requires custom Python code that must survive ComfyUI upgrades.
Complex to implement correctly. ComfyUI doesn't use TorchServe (which has
built-in Prometheus metrics).

### E. DCGM Exporter (Cluster-Level)

NVIDIA Data Center GPU Manager exporter as a DaemonSet. Provides GPU
utilization, temperature, power draw, memory per GPU across all nodes.

**Pros:** Industry standard. No per-application changes. Comprehensive GPU
metrics. One deployment covers all GPU workloads (ComfyUI, training, etc.).

**Cons:** Cluster infrastructure change (outside this repo). Per-node, not
per-pod — needs correlation with pod scheduling to attribute metrics.

### F. Platform-Service Prometheus Middleware

Add `prometheus/client_golang` to the platform-service. HTTP middleware for
request metrics. Workspace/instance count gauges.

**Effort:** Medium — add dependency, write middleware, add `/metrics` endpoint.
Same pattern as the dispatcher.

## Chosen Approach: Phased Rollout

### Phase 1 — Dispatcher Metrics Enhancement (highest ROI)

Expose queue depth, pod health, and backend errors from data the dispatcher
already collects. Add a ServiceMonitor for the dispatcher's `/metrics`
endpoint. This alone provides the most critical production signals.

### Phase 1.5 — ComfyUI-api-tools (quick GPU visibility)

Add the plugin as a custom node for per-pod GPU utilization and VRAM metrics.
Requires a ServiceMonitor or scrape config to reach individual pod metrics
endpoints.

### Phase 2 — Platform-Service Instrumentation

Add Prometheus middleware + `/metrics` endpoint. Workspace/instance gauges,
HTTP request metrics, dispatcher proxy latency.

### Phase 3 — Custom Execution Metrics (if needed)

If Phase 1 reveals gaps in inference-level visibility, write a lightweight
ComfyUI server extension that hooks the ProgressHandler API and exports
execution duration histograms as Prometheus metrics. Evaluate after operating
with Phase 1+2 data.

### Deferred — DCGM Exporter

Recommend deploying cluster-wide DCGM Exporter separately (tcluster infra
change). Not blocking for Phase 1.

## Phase 1 Detailed Design

### 1.1 New Dispatcher Metrics

Add to `dispatcher/internal/metrics/metrics.go`:

```go
// PoolQueueDepth reports the current queue depth (running + pending)
// per pod in each pool. Updated every poll cycle (~10s).
PoolQueueDepth = promauto.NewGaugeVec(
    prometheus.GaugeOpts{
        Name: "dispatcher_pool_queue_depth",
        Help: "Current queue depth (running + pending) per pod.",
    },
    []string{"pool", "pod"},
)

// PoolPodsTotal reports the number of pods per pool by health state.
PoolPodsTotal = promauto.NewGaugeVec(
    prometheus.GaugeOpts{
        Name: "dispatcher_pool_pods_total",
        Help: "Number of pods per pool by health state.",
    },
    []string{"pool", "state"},  // state: "healthy", "unhealthy"
)

// BackendErrors counts errors when communicating with ComfyUI pods,
// classified by the operation stage that failed.
BackendErrors = promauto.NewCounterVec(
    prometheus.CounterOpts{
        Name: "dispatcher_backend_errors_total",
        Help: "Errors communicating with ComfyUI backend pods.",
    },
    []string{"pool", "stage"},  // stage: "queue_poll", "prompt", "history", "output"
)
```

### 1.2 Publish Pod State After Each Poll Cycle

In `PodRegistry.PollQueueDepths()`, after updating pod state, call a new
function to sync metrics:

```go
func (pr *PodRegistry) publishMetrics() {
    pr.mu.RLock()
    defer pr.mu.RUnlock()

    healthy, unhealthy := 0, 0
    for _, pod := range pr.pods {
        metrics.PoolQueueDepth.WithLabelValues(pr.poolName, pod.IP).Set(float64(pod.QueueSize))
        if pod.Healthy {
            healthy++
        } else {
            unhealthy++
        }
    }
    metrics.PoolPodsTotal.WithLabelValues(pr.poolName, "healthy").Set(float64(healthy))
    metrics.PoolPodsTotal.WithLabelValues(pr.poolName, "unhealthy").Set(float64(unhealthy))
}
```

**Stale pod cleanup:** When pods are removed from the registry (DNS update),
delete their `PoolQueueDepth` label set to avoid stale gauge values:

```go
metrics.PoolQueueDepth.DeleteLabelValues(pr.poolName, ip)
```

### 1.3 Tune Histogram Buckets

Replace `prometheus.DefBuckets` with inference-appropriate buckets:

```go
Buckets: []float64{1, 2.5, 5, 10, 15, 30, 60, 120, 300}
```

Default buckets top out at 10s, but ComfyUI inference commonly runs 10-120s+.

### 1.4 Record Backend Errors

In the dispatcher's ComfyUI client calls (`submitPrompt`, `getHistory`,
`getOutput`), increment `BackendErrors` on failure:

```go
metrics.BackendErrors.WithLabelValues(pool, "prompt").Inc()
```

Similarly, in `PollQueueDepths` when a pod poll fails:

```go
metrics.BackendErrors.WithLabelValues(pr.poolName, "queue_poll").Inc()
```

### 1.5 ServiceMonitor for Dispatcher

Create `gitops/production/dispatcher/servicemonitor.yaml`:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: comfyui-dispatcher
  namespace: comfyui
  labels:
    app.kubernetes.io/part-of: comfyui-metrics
    tcluster.jamandtea.net/managed-by: gitops
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: comfyui-dispatcher
  namespaceSelector:
    matchNames:
      - comfyui
  endpoints:
    - port: http
      path: /metrics
      interval: 15s
```

**Prerequisite:** The `comfyui` namespace must be added to the Alloy
`alloy-metrics` ServiceMonitor discovery list. Currently only `gpu-operator`,
`cert-manager`, `envoy-gateway-system`, and `kube-system` are scraped. This
requires a change to the tcluster monitoring Helm values
(`prometheusOperatorObjects.serviceMonitors.namespaces`).

### 1.6 Dispatcher Service Label Check

The ServiceMonitor selector expects `app.kubernetes.io/name: comfyui-dispatcher`
on the dispatcher's Service. Verify this label exists in
`gitops/production/dispatcher/service.yaml` or add it.

## Phase 1.5 Detailed Design

### Add ComfyUI-api-tools Custom Node

Add to `containers/comfyui/custom-nodes.txt`:

```
https://github.com/brantje/ComfyUI-api-tools.git
```

This installs the plugin at build time and exposes
`/api-tools/v1/metrics` on port 8188 of every ComfyUI pod.

### Scraping Pod-Level Metrics

ComfyUI pods are dynamically created by the dispatcher (production pools) and
platform-service (dev workspaces). Two options for scraping:

**Option A: Pod annotations + Alloy pod discovery**

Add Prometheus scrape annotations to pool pod templates (in
`dispatcher/internal/k8s/resources.go`) and workspace templates:

```yaml
annotations:
  prometheus.io/scrape: "true"
  prometheus.io/port: "8188"
  prometheus.io/path: "/api-tools/v1/metrics"
```

This requires Alloy to be configured for annotation-based pod discovery
(needs verification).

**Option B: Dispatcher scrapes and re-exports**

Have the dispatcher poll each pod's `/api-tools/v1/metrics` alongside its
existing `/queue` poll, and re-export as aggregated Prometheus metrics with
pool/pod labels. Keeps scrape config centralized.

## Open Questions

1. **Alloy namespace configuration:** Adding `comfyui` to the
   `alloy-metrics` ServiceMonitor namespace list is a cluster-level change
   (on tcluster, the monitoring values). On another cluster, whatever selects
   ServiceMonitors needs to include the application's namespace.

2. **Alloy pod annotation scraping:** Does the current Alloy config support
   `prometheus.io/scrape` annotations on pods, or only ServiceMonitor CRDs?
   This affects how we scrape ComfyUI pod metrics (Phase 1.5).

3. **ComfyUI-api-tools reliability:** The plugin has limited community
   adoption. Should we vendor/fork it, or accept the dependency? Does it
   interfere with ComfyUI API mode (`--disable-auto-launch`)?

4. **Histogram bucket tuning:** The proposed buckets (`1, 2.5, 5, 10, 15, 30,
   60, 120, 300`) are a guess. We should validate against real inference
   latencies after Phase 1 is live and adjust.

5. **Pod IP label cardinality:** Using pod IP as a label on
   `dispatcher_pool_queue_depth` may cause cardinality issues if pods churn
   frequently. Consider using a pod index or limiting to pool-level
   aggregation if this becomes a problem.

6. **DCGM Exporter:** Is this already deployed on tcluster or planned? If so,
   Phase 1.5 (ComfyUI-api-tools) may be unnecessary for GPU metrics.

7. **Grafana dashboard ownership:** Who builds and maintains the dashboards?
   Should they live as JSON in this repo (provisioned via GitOps) or be
   created manually in Grafana Cloud?

## Phase 1 TODO List

- [x] Add new metric definitions to `dispatcher/internal/metrics/metrics.go`
      (`PoolQueueDepth`, `PoolPodsTotal`, `BackendErrors`)
- [x] Update histogram buckets on `RequestDuration` for inference latencies
- [x] Add `publishMetrics()` to `PodRegistry`, call after each poll cycle
- [x] Add stale pod metric cleanup in `UpdateFromDNS()` when pods are removed
- [x] Increment `BackendErrors` in `PollQueueDepths()` on poll failure
- [x] Increment `BackendErrors` in handler when ComfyUI prompt/history/output
      calls fail
- [x] Verify dispatcher Service labels match ServiceMonitor selector
- [x] Create `gitops/production/dispatcher/servicemonitor.yaml`
- [x] Add ServiceMonitor to production kustomization.yaml
- [x] Request `comfyui` namespace be added to Alloy ServiceMonitor scrape
      config (tcluster PR or manual)
- [x] Write tests for new metrics (extend existing `metrics_test.go`)
- [x] Deploy and verify metrics appear in Grafana Cloud
- [ ] Build initial Grafana dashboard (queue depth, latency percentiles,
      error rate, pod health)

## Phase 1 Additions (implemented 2026-04-07/08)

### OTEL Distributed Tracing

Added OpenTelemetry tracing to the dispatcher despite being listed as a
non-goal initially. Low effort since the Go OTEL SDK + Alloy receiver
were already in place. Instrumented spans: `submitPrompt`,
`pollForCompletion`, `generateImage`, `editImage`, and all outbound HTTP.

- [x] Add `internal/tracing/tracing.go` — OTLP HTTP exporter via env vars
- [x] Instrument handler spans with `comfyui.*` attributes
- [x] Wrap outbound HTTP with `otelhttp` transport
- [x] Add OTEL env vars to deployment.yaml

### Data Pipeline (Bento Events + S3 Images)

Added async pipeline that uploads generated images to S3 and sends
structured completion events to Bento for analytics/dataset building.

- [x] Create `internal/datapipe/` package (datapipe.go, s3.go, bento.go)
- [x] Add `DataPipe datapipe.Emitter` to handler Deps (nil-safe)
- [x] Emit from `submitPrompt` (wait=true), `generateImage`, `editImage`
- [x] Add EVENTS_ENDPOINT, IMAGES_BUCKET env vars to deployment.yaml
- [x] Create the images bucket (`your-bucket-images`) and give the dispatcher's service account write access (IRSA on EKS)
- [x] Add IRSA annotation to dispatcher ServiceAccount
- [x] Write datapipe tests (schema validation, buffer overflow, toggles)

> Later change: the Bento event sender (`bento.go`, `EVENTS_ENDPOINT`) was removed. Job events now go to the Redis stream described in [010-jobs-api.md](010-jobs-api.md), and `datapipe` only uploads images to S3 for the legacy endpoints.

See [the observability guide](../guides/observability.md) for the operational guide.

## Metrics at the Snapshot (2026-06)

What `dispatcher/internal/metrics/metrics.go` exports today. The platform service exports no Prometheus metrics.

| Metric | Type | Labels |
|---|---|---|
| `dispatcher_requests_total` | Counter | `pool`, `workflow`, `method`, `status` |
| `dispatcher_request_duration_seconds` | Histogram (buckets 1 to 300s) | `pool`, `workflow` |
| `dispatcher_warmup_total` | Counter | `pool`, `outcome` |
| `dispatcher_pool_info` | Gauge (always 1) | `pool`, `vram_source`, `policy`, `pool_class` |
| `dispatcher_pool_declared_peak_vram_mib` | Gauge | `pool` |
| `dispatcher_workflow_missing_vram_annotation_total` | Counter | `workflow` |
| `dispatcher_pool_queue_depth` | Gauge | `pool`, `pod` |
| `dispatcher_pool_pods_total` | Gauge | `pool`, `state` |
| `dispatcher_backend_errors_total` | Counter | `pool`, `stage` |
| `dispatcher_redis_connected` | Gauge | (none) |
| `dispatcher_jobs_total` | Counter | `workflow`, `outcome` |
| `dispatcher_jobs_active` | Gauge | `workflow` |
| `dispatcher_job_duration_seconds` | Histogram (buckets 1 to 300s) | `workflow`, `outcome` |
| `dispatcher_s3_operations_total` | Counter | `direction`, `outcome` |
| `dispatcher_redis_operations_total` | Counter | `op`, `outcome` |
| `dispatcher_reaper_runs_total` | Counter | `outcome` |
| `dispatcher_reaper_jobs_timed_out_total` | Counter | (none) |

The `gpu_tier` label on `dispatcher_pool_info` described above was later replaced by `vram_source` and `pool_class`, with the declared peak VRAM exposed as its own gauge. The Jobs API metrics come from [010-jobs-api.md](010-jobs-api.md).

## Later Phases (Summary)

**Phase 1.5 — ComfyUI GPU Metrics**
- Add `ComfyUI-api-tools` to `custom-nodes.txt`
- Configure scraping (pod annotations or dispatcher re-export)
- Validate plugin works in API mode

**Phase 2 — Platform-Service Instrumentation**
- Add `prometheus/client_golang` dependency
- HTTP request metrics middleware (same pattern as dispatcher)
- Workspace and instance count gauges
- `/metrics` endpoint + ServiceMonitor
- Dispatcher proxy latency metrics

**Phase 3 — Execution-Level Metrics (conditional)**
- Evaluate gaps after operating with Phase 1+2
- If needed: lightweight ComfyUI extension using ProgressHandler API
- Export per-workflow execution duration histograms
- Consider adapting ProfilerX's approach for production use

**Deferred — Infrastructure**
- DCGM Exporter deployment (tcluster infra)
