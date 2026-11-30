# Lessons: Silent Warmup Failures and Lowest-IP Routing

> **About this record.** People and AI coding agents wrote this incident write-up together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Per-checkpoint warmup overrides, asset-free `.warmup.json` inputs, the `dispatcher_warmup_total` metric and optimistic queue debit are all in the dispatcher. A per-job VRAM snapshot and periodic re-warm were not built.

## Context

In April 2026 an early production session sent about 20 jobs through the Jobs API to two pools: a text-to-image pool (`t2i-qwen`) on A100 40GB GPUs and an image-edit pool (`edit-qwen`) on L40S 48GB GPUs. Every job succeeded, but first requests were slow (80-120 s against 2-40 s warm), and load was badly uneven across pods. The analysis used the dispatcher's job event stream, DCGM framebuffer metrics and the dispatcher's logs.

## Findings

1. **Warmup silently did nothing for the edit pool.**
   - The warmup workflow was the pool's alphabetically first workflow. For the edit pool that workflow had a `LoadImage` node referencing a file that does not exist on a fresh pod, so ComfyUI rejected it with HTTP 400 before running anything.
   - The registry cleared the pod's `Warming` flag whether or not warmup succeeded, and logged "warmup complete" either way.
   - Every edit-pool pod therefore served its first real request cold. The text-to-image pool escaped by luck, because its first workflow needed no input files.
2. **Pod replacement multiplies the damage.** Pods on the edit pool were replaced several times in a day (node churn on preemptible capacity). Each replacement was a cold pod waiting to happen.
3. **The balancer degenerated to lowest IP.** `BestPod` picked the smallest queue and broke ties by IP, using `/queue` polls every 10 s. Jobs arrived faster than polls and finished within one poll interval, so most snapshots showed every pod at zero, and the lowest-IP pod took 8 of 10 jobs in one pool and 4 of 7 in the other.
4. **About 1 GiB of VRAM headroom means eviction.** The edit model's working set filled 97-98% of the card. ComfyUI's pressure-driven memory manager will evict the whole model to fit an unexpected allocation. The pool with 9 GiB of headroom kept its model resident for hours.
5. **A 30 s DCGM scrape is too coarse for per-job attribution.** Utilization was at or above 10% in only 7 of 306 samples. Framebuffer usage is good enough for capacity questions; utilization, tensor activity and power are not at that cadence.
6. **No dashboard showed any of this.** Warmup outcome, pod age, per-pod load skew and VRAM headroom were all invisible until someone reconstructed them from logs.

## Lessons

- **Warmup must use an asset-free workflow chosen on purpose, and must report failure.** Never "the first workflow in the list".
- **Debit a pod's queue optimistically at dispatch time.** Stale polls then stop collapsing onto one pod. This only works within one dispatcher replica; several replicas would need a shared counter.
- **Leave real VRAM headroom.** Choose a smaller (for example fp8) checkpoint or a larger GPU rather than running at 97%. Do not use `--highvram` to pin a model that barely fits, because any larger input will OOM-kill the pod.
(`--highvram` became the default for pool pods (API mode) on 2026-04-29, with ComfyUI v0.20.1 (d1c53a3), after [017](017-pool-strategy-improvements.md) found models reloading on every prompt. The OOMs it then caused on 40 GB and 48 GB cards are in the [GPU fleet migration write-up](rca-2026-04-29-gpu-fleet-migration.md).)
- **Measure what you route on.** Track warmup outcomes, pod age, per-pod request counts and headroom percentage. Scrape DCGM at 10 s, or snapshot `/system_stats` per job.
- **Validate every workflow against a clean pod** in CI, so missing-asset references fail before they reach warmup.

## Recommendations and priority (as recorded)

- **Window analysed:** 2026-04-23, about 20 minutes, 20 jobs. **Severity:** none (no failed jobs); performance-only findings.

| # | Finding | Fix | Priority |
|---|---|---|---|
| 1 | Edit-pool warmup silently fails with HTTP 400 | Explicit warmup workflow; propagate errors | P0 |
| 2 | Edit pool on spot capacity; preemption drives cold pods | Hard-require on-demand or capacity-block nodes for the edit pool, or add one replica | P1 |
| 3 | Load balancer degenerates to lowest IP at this job rate | Optimistic queue debit on dispatch | P1 |
| 4 | L40S 97% full; edit pool evicts under pressure | Evaluate an fp8 edit checkpoint; add a per-job VRAM snapshot | P2 |
| 5 | DCGM 30 s cadence too coarse | Drop to 10 s; add a per-job `/system_stats` snapshot | P2 |
| 6 | No dashboard surfaces these failures | Ship a `comfyui-pool-health` dashboard; add a warmup counter; a pod label on request metrics; the capacity-type label in kube-state-metrics | P1 |

The original also proposed alert rules on warmup failures, cold pool pods and new spot GPU nodes, and, as an open question, a CI check that validates every workflow JSON against a clean pod. The `comfyui-pool-health` dashboard was drafted in another repository and recorded as still needing to be pushed; it is not part of this release, and neither are the alert rules, the 10 s DCGM scrape, the per-job VRAM snapshot or the CI check. Of the fixes above, the ones in this release are listed in the next section.

## What changed in the code

- `warmupOverrides` in `pool-config.yaml` (keyed by checkpoint) and `poolClassDefaults.warmupWorkflow` choose the warmup workflow explicitly.
- `<workflow>.warmup.json` files supply asset-free warmup inputs alongside the workflow.
- `runWarmup` logs success and failure distinctly and increments `dispatcher_warmup_total{pool,outcome}`. It still clears `Warming` on failure, on the reasoning that a cold pod is better than a permanently stuck one.
- `BestPodAndDebit` adds an in-process optimistic debit to the polled queue depth.
- The perf-report script (`scripts/dispatcher-perf-report.py`) regenerates job, pod, node and VRAM tables for any time window from the event stream and Prometheus.
