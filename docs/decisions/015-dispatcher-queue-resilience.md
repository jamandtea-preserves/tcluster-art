# 015: Queue Resilience: Deadlines, Back-Pressure and Pool Classes

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Designed, not built. The pool split landed: one pool per base checkpoint ([004](004-next-gen-dispatcher.md)) and the `critical`/`standard` pool classes ([017](017-pool-strategy-improvements.md)). The queue changes below did not: there is no queue-wait metric, deadlines still count from job creation, there is no `Retry-After` and no retry on pod failure.

## Context

An evaluation sweep submitted 350 jobs in one burst to a pool of two pods that together drained an estimated 6-12 jobs a minute. The pods stayed healthy and busy, but jobs began timing out. The cause was that **a job's deadline started at creation, not at execution**, so time in the queue used up the budget:

```
submit -> queued 6 min -> deadline (5 min) passed -> timeout
retry  -> queued 7 min -> timeout ...
```

Once the queue is longer than the deadline can absorb, every new job is dead on arrival. The system spends its effort accepting, storing and expiring work while the clients see a 100% failure rate.

A separate analysis of interactive traffic found that **model swapping**, not render time, dominated latency. A pod switching between a text-to-image model and an image-edit model reloaded about 20-40 GB of weights. The penalty was estimated at 30-60 s a swap, inferred from bimodal render times rather than measured, and was estimated to roughly double the average latency. Interactive load was also spiky: a few images within 30 s, then minutes of quiet.

## Decision (proposed tiers)

| Tier | Change | Priority |
|---|---|---|
| T1 | `comfyui_job_queue_wait_seconds` histogram, plus `queue_ms` in the completion log | P1 |
| T2 | Split the deadline into `queue_timeout` (counted from creation, for queued jobs) and `execution_deadline` (counted from start, for running jobs) | P1 |
| T3 | Per-pool `maxQueueDepth`: return `503` with `Retry-After` when exceeded, and count rejections | P2 |
| T4 | Opt-in single retry on infrastructure failure (connection reset, EOF), never on a workflow error | P2 |
| T5 | Graceful drain on node termination notices: stop routing new work, let in-flight jobs finish, retry the rest | P3 |

A rough sizing rule for T3: `maxQueueDepth ≈ (deadline − avg_render) / avg_render × pods`.

**Pools: built.** Split pools by base model so each pool keeps its weights resident (004), and by class:

| | `critical` | `standard` |
|---|---|---|
| For | Production traffic | Evals, experiments, dev |
| Scheduling | Higher priority class and queue | Yields to `critical` |
| Replicas | Per `poolClassDefaults` | Fewer, fixed |

The workflow's `.meta.json` sets the class with `resources.pool_class`.

**Autoscaling: not built.** Scale `critical` pools on `comfyui_pool_queue_depth` (for example with a KEDA `ScaledObject`), keep at least one warm pod per pool, and alert when p95 queue wait passes about 30 s.

## Consequences

- Until T1 and T2 land, size deadlines generously for batch clients and make evaluation tools throttle their own submissions.
- The pool split is the largest throughput win that shipped. Mixing base models in one pool costs more than it saves, even on GPUs with room for both ([rca-2026-04-29](rca-2026-04-29-gpu-fleet-migration.md)).
- Declared VRAM must come from measurement. Early estimates were low for every pool, and one sat within 100 MiB of a 40 GB card's limit. See 017 for the measurement method.
- Replica counts are static per pool class. Autoscaling is listed as future work.
