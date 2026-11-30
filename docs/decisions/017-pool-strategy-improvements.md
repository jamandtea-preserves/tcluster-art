# Design: Pool Strategy Improvements

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Landed: the `per-workflow` and `manual` policies, `--highvram` by default, ComfyUI v0.20.1 with PyTorch cu130, BiRefNet baked into the image, and `.warmup.json` files kept out of fingerprinting. Not built: TC-017-05 (pod, pool and timing fields in the Job response and logs), TC-017-10 (multi-workflow warmup), and the automated profiling and rebalancing directions.
> **At the snapshot no pools were running.** On 2026-06-18 the production pool policy was set to `none`, the dispatcher deleted every pool Deployment and the GPU nodes drained (d3d8889). Where this record says pools run, read it as the state before that date.

**Depends on**: [015-dispatcher-queue-resilience.md](015-dispatcher-queue-resilience.md)

Workflow names below (`t2i-qwen`, `edit-qwen`, `cnet-a`, ...) are illustrative stand-ins for the workflows we ran; what matters is which models each one loads.

## Context

The dispatcher groups ComfyUI workflows into GPU pools to minimize model
reloading. The current `optimized` policy groups by primary checkpoint only,
producing 3 pools for 11 workflows. A baseline eval run (23
entries across 9 workflows) revealed performance variance that requires
deeper investigation, and actual VRAM measurements that diverge
significantly from operator annotations.

**Prior art:** Design doc 015 §"Model Swap Thrashing — The Hidden Tax"
first identified the bimodal render time pattern (t2i-qwen at 6s vs 38s) in
the single-pool era, attributing it to cross-checkpoint model swaps. The
`optimized` policy was introduced to address that by separating fp8 and
bf16 checkpoints into different pools. This doc examines what happens
*within* checkpoint-homogeneous pools and finds that our observability
gaps prevent definitive root cause analysis.

## Observed Data (April 28, 2026)

### Duration bimodality in the fp8-critical pool

The `t2i-qwen` workflow showed a bimodal pattern within the fp8 pool:

```
t2i-qwen job sequence (fp8-critical pool, 2 pods):
  #   Time      Dur    Pattern
  1   15:11:31  50.3s  SLOW
  2   15:12:22   5.9s  FAST  (immediately after #1)
  3   15:22:29  53.5s  SLOW  (10 min gap)
  4   15:23:27   6.0s  FAST  (immediately after #3)
  5   15:23:55   5.8s  FAST  (immediately after #4)
  ...
```

**Important caveat:** Before t2i-qwen job #1, the fp8 pool had already
processed 9 jobs across cnet-b, cnet-a, and t2i-cutout —
workflows that share the same UNET, CLIP, and VAE. The warmup had also
run `t2i-qwen` with real inputs (`has_warmup_data: true`). With 14-17 GB of
VRAM headroom on the fp8 pods, no model eviction should have occurred.

**This means the 50s SLOW jobs may represent actual generation time,
and the 6s FAST jobs may be artificially fast due to ComfyUI's node
execution cache** (which caches intermediate node outputs between
consecutive same-workflow prompts). We cannot distinguish between these
hypotheses without per-pod routing data (`pod_ip`) and per-node execution
timing from ComfyUI.

See §"Observability prerequisites" below for what's needed to resolve
this.

### Actual VRAM usage vs metadata estimates

nvidia-smi on running pods (idle, no active inference):

| Pod | Pool | VRAM Used | VRAM Free | Meta estimate |
|-----|------|-----------|-----------|---------------|
| fp8-critical-1 | fp8 | 31,049 MB | 14,410 MB | ~18,000 MB |
| fp8-critical-2 | fp8 | 27,689 MB | 17,770 MB | ~18,000 MB |
| bf16-critical-1 | bf16 | 40,479 MB | 4,980 MB | ~23,800 MB |
| bf16-critical-2 | bf16 | 43,455 MB | 2,004 MB | ~23,800 MB |

The bf16 pool is nearly maxed out. One pod has only 2 GB free — barely
above ComfyUI's ~0.8 GB inference reserve. Eviction is likely occurring
on that pod. The metadata annotations undercount actual VRAM by 40-70%.

The two fp8 pods differ by 3.4 GB in VRAM usage, suggesting different
model sets are loaded — consistent with uneven warmup or different
workflow execution histories.

### Current pool layout vs workflow model sets

The `optimized` policy groups by primary checkpoint only:

```
fp8-critical (2 pods, L40S 46GB):
  checkpoint: qwen_image_2512_fp8_e4m3fn.safetensors
  workflows:  cnet-a, t2i-qwen, t2i-cutout, cnet-b, t2i-upscale, cnet-c

bf16-critical (2 pods, L40S 46GB):
  checkpoint: qwen_image_edit_2511_bf16.safetensors
  workflows:  edit-cnet-a, edit-cnet-b, edit-qwen
```

But the secondary models differ significantly within each pool:

| Workflow        | Primary | ControlNet              | BiRefNet         | Upscaler      |
|-----------------|---------|-------------------------|------------------|---------------|
| t2i-qwen           | fp8     | —                       | —                | —             |
| t2i-cutout | fp8     | —                       | BiRefNet-general | —             |
| cnet-a      | fp8     | CNet-Union-2602         | —                | —             |
| cnet-b       | fp8     | CNet-Union-2602         | —                | —             |
| cnet-c    | fp8     | CNet-Union-2602         | —                | —             |
| t2i-upscale   | fp8     | —                       | —                | 4x-UltraSharp |
| edit-cnet-a       | bf16    | diffusion_pytorch_model | —                | —             |
| edit-cnet-b          | bf16    | diffusion_pytorch_model | —                | —             |
| edit-qwen | bf16    | —                       | —                | —             |

### ComfyUI memory management behavior

ComfyUI keeps models resident in VRAM between prompts (lazy eviction).
Models are only evicted when `free_memory()` is called because a new
model needs space. The eviction order prioritizes models that are cheapest
to unload (most already offloaded → lowest ref count → smallest size).

With sufficient VRAM headroom, **all models for all workflows in a pool
can coexist simultaneously**, and switching between workflows is free.
The problem occurs when either:
- Total VRAM across all pool workflows exceeds GPU capacity (bf16 pool)
- Pods aren't uniformly warmed (fp8 pool — only one workflow run at warmup)

**ComfyUI also caches node execution results** between prompts. When
consecutive prompts share identical nodes (same model loader, same
parameters), those nodes return cached results without re-execution.
This can make same-workflow repeated jobs appear dramatically faster
(5-6s vs 50s) without any model loading difference — the cache skips
recomputation of shared graph segments, not just model loading.

### Warmup gaps and verification

The current warmup runs ONE workflow per pool (from `warmupOverrides`):
- fp8 pool: warms up `t2i-qwen` — does NOT load ControlNet Union, BiRefNet,
  or UpscaleModel
- bf16 pool: warms up `edit-qwen` — does NOT load the ControlNet
  used by `edit-cnet-a` and `edit-cnet-b`. Also runs with
  `has_warmup_data: false`, meaning the warmup prompt uses bare workflow
  JSON without real inputs — for edit workflows this may exercise a
  different execution path than real jobs.

**Critical gap:** The warmup log (`"warmup succeeded"`) only confirms
the ComfyUI prompt completed without error. It does not verify that:
- The expected models are actually loaded in VRAM
- The warmup inputs were representative of real job inputs
- The warmup exercised the same code/model path as real jobs
- Nothing was evicted between warmup completion and the first real job

**We need controlled warmup verification tests** (see
§"Observability prerequisites") before making further architectural
decisions based on assumed warmup behavior.

## Problem Statement

The pool strategy needs more intelligence than the current single-axis
grouping provides. The inputs required for good pool decisions are:

1. **Available VRAM** — actual GPU memory per node, not estimates
2. **Measured VRAM per workflow** — from DCGM/nvidia-smi during real
   execution, not from operator annotations. Workflows with conditional
   branches (e.g., different model paths based on input) may need
   multiple measurements. This may also require more than one warmup
   input per workflow.
3. **Workflow model overlap** — which models are shared across workflows,
   enabling zero-cost switching when co-located in a pool
4. **GPU budget** — how many GPUs are available/affordable; with unlimited
   GPUs, one pool per workflow is trivially optimal

Where these inputs come from is an open question:
- **Runtime profiling**: nodes could run benchmark workflows and record
  DCGM metrics, then cache the results. Where? ConfigMap? S3?
- **Offline profiling**: a standalone tool profiles workflows before
  deployment and writes results to `.meta.json`
- **Dynamic recalculation**: some inputs (GPU count, node types) change
  at runtime; pools could be recomputed periodically

The full solution is non-trivial. This design doc proposes two
immediate improvements that unblock manual tuning and provide the
infrastructure for future automation.

## Proposed Changes

### 1. New policy: `per-workflow`

One pool per workflow. Every workflow gets its own Deployment and
headless Service. No model swaps ever occur — each pod only runs one
workflow type.

**When to use:** Development/debugging, or when GPU budget allows it.
At current workflow count (9 critical + 2 standard = 11 workflows × 2
replicas = 22 GPUs), this is not practical for production. But it's
useful for isolating performance characteristics and establishing
baselines.

**Implementation:** Trivial — iterate manifests, emit one PoolSpec per
workflow. Peak VRAM and pool class come from the workflow's own metadata.

```go
func ComputePerWorkflow(manifests map[string]*fingerprint.WorkflowManifest,
    cfg *config.PoolConfig) PolicyResult {
    annotated := annotatedManifests(manifests)
    pools := make([]PoolSpec, 0, len(annotated))
    for name, m := range annotated {
        pc := m.PoolClass
        if pc == "" { pc = "critical" }
        pools = append(pools, PoolSpec{
            Name:        SanitizePoolName(name) + "-" + pc,
            Checkpoints: []string{m.Checkpoint},
            Workflows:   []string{name},
            PeakVRAMMib: m.PeakVRAMMib,
            VRAMSource:  m.VRAMSource,
            PoolClass:   pc,
            WarmupWorkflow: name,
            MinReplicas: cfg.ReplicasForPoolClass(pc),
            MaxReplicas: cfg.ReplicasForPoolClass(pc),
        })
    }
    sort.Slice(pools, func(i, j int) bool { return pools[i].Name < pools[j].Name })
    return PolicyResult{Pools: pools}
}
```

### 2. New policy: `manual`

Operator assigns workflows to named pools via a `pool` field in the
workflow's `.meta.json` `resources` block:

```json
{
  "resources": {
    "peak_vram_mib": 32256,
    "pool_class": "critical",
    "pool": "fp8-t2i-qwen"
  }
}
```

The dispatcher groups workflows by their declared `pool` value.
Workflows without a `pool` field go into a `generic-{pool_class}` pool.

**Metadata changes:**
- Add `Pool` field to `fingerprint.WorkflowManifest`
- Add `pool` field to `config.WorkflowResources` (in `.meta.json`)
- No change to `pool-config.yaml` — pool names come from the metadata

**When to use:** When the operator knows better than the algorithm.
Allows immediate experimentation with pool layouts based on observed
VRAM and model overlap data, without waiting for automated profiling.

### 3. Multi-workflow warmup

Independent of the pool policy, the warmup should pre-load ALL
secondary models in the pool, not just the ones used by a single
warmup workflow. Two approaches:

**A) Run all workflows as warmup prompts (sequential):**
Each workflow gets a warmup prompt submitted in sequence during pod
discovery. Slowest but most correct — every model path is exercised.

**B) Run the "superset" workflow (single prompt):**
The pool policy identifies which workflow loads the most models
(primary + secondary union) and uses that as the warmup. Faster
startup, but only works when one workflow is a true superset. If no
superset exists, falls back to approach A.

The warmup workflow selection should be computed by the policy, not
configured manually. The policy already knows the model fingerprints.

## Observability Prerequisites

Before making further pool architecture decisions, we need to close
the observability gaps that prevented definitive root cause analysis
during the baseline eval run. These are prerequisites, not
follow-ups.

### Pod routing visibility

**Problem:** The `jobworker: job completed` log line does not include
`pod_ip` at INFO level (only at DEBUG via the router). Without this,
we cannot correlate job timing to specific pods, making it impossible
to distinguish "both pods are slow" from "one pod is slow and the
other is fast."

**Fix:** Add `pod_ip` to the job completion log. One line change in
`jobworker/worker.go`. (See 015 §Tier 1 which proposed `queue_ms` in
the same log line — these should ship together.)

### Warmup verification

**Problem:** Warmup "success" only means the ComfyUI prompt returned
without error. We have no evidence that the expected models are in
VRAM afterward.

**Needed:** A controlled test procedure:
1. Drain and replace a pool pod (or start a fresh one)
2. Monitor DCGM `DCGM_FI_DEV_FB_USED` at 1s resolution throughout
3. Observe warmup execution — record VRAM step function
4. Submit one job per workflow in the pool, serially
5. For each: record VRAM before/after, wall clock, pod_ip, and
   ComfyUI's per-node execution log
6. Repeat the sequence — compare timing to distinguish node cache
   effects from model loading
7. Document the VRAM state after warmup vs after a full workflow cycle

This test would definitively answer: what does warmup actually load,
what does each workflow additionally need, and how much of the timing
variance is node caching vs model loading vs actual inference time.

### Node execution cache awareness

**Problem:** ComfyUI caches node results between prompts. Consecutive
same-workflow jobs benefit from this cache (model loader nodes return
cached results), producing artificially fast times that don't reflect
real generation cost. Our eval timing data conflates cache-hot and
cache-cold execution.

**Needed:** Understand what ComfyUI caches (per-node output keyed on
inputs), how to control it (`--cache-lru N`, `--cache-none`), and
whether the eval harness should disable caching for timing accuracy
or exploit it for throughput testing.

### Per-pod VRAM monitoring

**Problem:** We had to `kubectl exec nvidia-smi` manually on each pod.
There's no continuous VRAM metric correlated to pool/workflow.

**Available:** DCGM exporter publishes `DCGM_FI_DEV_FB_USED` per GPU
via Prometheus. Correlating GPU → pod → pool requires joining across
Kubernetes labels. The dispatcher could expose
`dispatcher_pool_vram_used_bytes{pool, pod_ip}` directly, or we build
a Grafana dashboard that joins DCGM metrics with pod labels.

### Job record retention

**Problem:** Completed job records (which include `pod_ip`) expire from
Redis immediately. Post-hoc routing analysis is impossible.

**Fix options:**
- Retain completed records for 1-24 hours in Redis (configurable TTL)
- Include `pod_ip` in bento event stream (already written to S3)
- Add `pod_ip` as a label on `dispatcher_job_duration_seconds` metric
  (cardinality concern with many pods, but manageable at our scale)

## Cross-References

| Topic | Prior doc | Status | Relevance to 017 |
|-------|-----------|--------|-------------------|
| Bimodal render times | 015 §Model Swap Thrashing | Identified | Same pattern observed within checkpoint-homogeneous pools; cause may differ |
| `pod_ip` for output fetch | 014 §Root Cause 1 | Fixed | Fix uses `pod_ip` for output fetch; 017 needs it for routing observability |
| `queue_ms` in completion log | 015 §Tier 1 | Proposed, not implemented | Should ship alongside `pod_ip` addition (TC-017-04) |
| Queue-aware deadlines | 015 §Tier 2 | Proposed | Independent of pool strategy but affects eval sweep behavior |
| Graceful pod drain | 015 §Tier 5 | Proposed | EndpointSlice watcher (implemented) addresses part of this |
| Workflow SHA in response | (none) | New | Clients can't verify which workflow version processed their job |
| Model readiness health check | (none) | New | Dispatcher can't distinguish "pod responding" from "models loaded" |

## Finding: ComfyUI Dynamic VRAM Is the Dominant Performance Cost

### Correlated timeline analysis (April 29 eval run)

By correlating three log sources — the `evals/` harness run log,
the dispatcher pod logs, and the ComfyUI pod
logs from Loki/Grafana Cloud — we built a complete per-pod timeline of
what happened during the baseline sweep.

The ComfyUI pod logs show `LOAD:` events (model requested from CPU RAM
to GPU VRAM) and `STAGED:` events (model weights prepared for dynamic
loading). This reveals exactly when and why models are being loaded.

**Key observation: the QwenImage UNET is reloaded on nearly every
prompt, even on the same pod, even with 14+ GB of VRAM headroom.**

Example from fp8 pod A during the sweep:
```
00:31:37  fp8-A  >>> GOT PROMPT
00:31:54  fp8-A  LOAD:QwenImage              ← 19,484 MB UNET loaded
00:32:39  fp8-A  <<< Prompt executed in 62.0s

00:32:53  fp8-A  >>> GOT PROMPT (cnet-b)
00:33:01  fp8-A  LOAD:QwenImage              ← same UNET reloaded!
00:33:01  fp8-A  LOAD:QwenImageFunControlNet ← ControlNet loaded
00:33:38  fp8-A  <<< Prompt executed in 42.4s

00:33:43  fp8-A  >>> GOT PROMPT (cnet-a)
                  (no LOAD: — models still resident from previous prompt)
00:34:14  fp8-A  <<< Prompt executed in 35.9s  ← FAST: no reload
```

**Prompts with `LOAD:QwenImage`: 42-82s execution time.**
**Prompts without `LOAD:`: 13-36s execution time.**
**The delta (30-45s) is UNET transfer from CPU RAM to GPU VRAM.**

### Root cause: default NORMAL_VRAM mode

Our ComfyUI pods are running v0.16.3 with this entrypoint:
```bash
exec python3 main.py --listen 0.0.0.0 --port 8188 --disable-auto-launch
```

No memory management flags are passed. Per the ComfyUI CLI args
source code (`comfy/cli_args.py` at v0.16.3), the relevant flags are:

| Flag | VRAMState | Behavior |
|------|-----------|----------|
| *(none — default)* | `NORMAL_VRAM` | "models will be unloaded to CPU memory after being used" |
| `--highvram` | `HIGH_VRAM` | "keeps them in GPU memory" |
| `--gpu-only` | `HIGH_VRAM` | same + forces text encoders on GPU too |
| `--disable-dynamic-vram` | (unchanged) | falls back to estimate-based loading |

**The default `NORMAL_VRAM` mode offloads models to CPU after each
prompt.** This is designed for consumer GPUs with limited VRAM, not
for L40S 46 GB GPUs running an API server where the same models are
needed repeatedly.

The `--highvram` flag help text is explicit: *"By default models will
be unloaded to CPU memory after being used. This option keeps them in
GPU memory."*

Additionally, ComfyUI's Dynamic VRAM system (introduced around v0.16)
uses memory-mapped weight staging — model weights are mapped from disk
into CPU RAM and faulted into VRAM on demand. The `STAGED:` log lines
show this staging happening every prompt, with totals often exceeding
physical VRAM (e.g., 46,150 MB staged on a 46 GB GPU). This is the
expected behavior of memory-mapped loading where "staged" means
"addressable," not "resident."

### VRAM budget feasibility for --highvram

Measured model sizes from ComfyUI pod logs:

| Model | Size (MB) | Used by |
|-------|-----------|---------|
| QwenImage (fp8 UNET) | 19,484 | t2i-qwen, t2i-cutout, cnet-a, cnet-b, t2i-upscale, cnet-c |
| QwenImage (bf16 UNET) | 38,968 | edit-cnet-a, edit-cnet-b, edit-qwen |
| QwenImageTEModel_ (CLIP) | 7,910 | all workflows |
| WanVAE | 242 | all workflows |
| QwenImageFunControlNet | 3,349 | cnet-a, cnet-b, cnet-c |
| BiRefNet-general | ~500 | t2i-cutout |
| 4x-UltraSharp | ~65 | t2i-upscale |

**fp8 pool — all models resident:**
19,484 + 7,910 + 242 + 3,349 + 500 + 65 = ~31,550 MB
Available: 46,068 MB. **Headroom: ~14.5 GB. `--highvram` is safe.**

**bf16 pool — all models resident:**
38,968 + 7,910 + 242 = ~47,120 MB (without ControlNet)
Available: 46,068 MB. **Does NOT fit.** The bf16 UNET alone is 39 GB.
Adding CLIP (7.9 GB) pushes past the GPU capacity. `--highvram` will
likely cause OOM or force eviction of CLIP during inference.

With the bf16 ControlNet (`diffusion_pytorch_model`, used by edit-cnet-a
and edit-cnet-b): 47,120 + ~2,600 = ~49,720 MB. Far exceeds the GPU.

### Additional finding: BiRefNet downloaded at runtime

The Loki logs show BiRefNet being downloaded from the internet on
first use: `"Cache check: Model directory not found"` followed by
`"Downloading BiRefNet-general.safetensors..."`. This model is not
pre-cached in the container image or on the shared PVC. First
`t2i-cutout` job on a fresh pod pays a ~6s download penalty in
addition to model load time.

### Additional finding: ComfyUI version is significantly behind

We are running **v0.16.3**. The latest release is **v0.20.1** (April
27, 2026). Notable changes in later versions:
- **v0.18.0**: `comfy-aimdo 0.2.12` with "improved RAM pressure
  release strategies" — may improve Dynamic VRAM behavior
- Multiple memory management improvements in v0.17-v0.20

### Corrected understanding of bimodal timing

The bimodal pattern (6s vs 50s) first identified in 015 and observed
again in our baseline sweep is now explained:

- **SLOW (50s):** ComfyUI offloaded the UNET to CPU after the
  previous prompt (default `NORMAL_VRAM` behavior). The next prompt
  must reload 19-39 GB from CPU RAM to GPU VRAM. This PCIe transfer
  takes 30-45s.
- **FAST (6-15s):** The UNET happened to still be resident in VRAM —
  either because the previous prompt used the same model and
  offloading hadn't completed, or because of ComfyUI's node execution
  cache returning cached intermediates.

This is NOT a pool grouping issue. It's a ComfyUI launch flag issue.
The same bimodal pattern will occur even with perfect pool grouping as
long as `NORMAL_VRAM` mode offloads the UNET between prompts.

## Post-Deploy Observations (April 29, 2026)

### --highvram deployment confirmed

After deploying ComfyUI v0.20.1 with `--highvram`, all pool pods
report the correct VRAM state on startup:

```
fp8-a:      Set vram state to: HIGH_VRAM   Total VRAM 40440 MB
fp8-b:      Set vram state to: HIGH_VRAM   Total VRAM 40440 MB
flux-a:     Set vram state to: HIGH_VRAM   Total VRAM 40440 MB
bf16-a:     Set vram state to: HIGH_VRAM   Total VRAM 45458 MB
bf16-b:     Set vram state to: HIGH_VRAM   Total VRAM 45458 MB
```

The fp8 and flux pods landed on A100-40GB nodes (40,440 MB). The bf16
pods landed on L40S nodes (45,458 MB). This is a node scheduling
difference — the bf16 pool's peak_vram_mib of 46,000 MB requires
L40S (46 GB), while the fp8 pool's 32,256 MB fits on either.

### Warmup data files removed — ConfigMap size fix

Both `.warmup.json` files were removed from the ConfigMap:
- `edit-qwen.warmup.json` (466 KB, base64-encoded image) —
  removed for ConfigMap size limit (exceeded 256 KB annotation limit,
  blocked ArgoCD sync)
- `t2i-qwen.warmup.json` (856 bytes, text-only) — removed because
  `LoadWorkflows()` was parsing it as a workflow, causing
  fingerprinting to fail → zero pools → all pool deployments deleted

A `.warmup.json` exclusion filter was added to both `LoadWorkflows()`
and `sync-workflows.py` to prevent recurrence. Warmup data files will
need a separate storage mechanism (S3 or dedicated ConfigMap) — this
is a follow-up item.

### Current warmup behavior: single workflow, no real inputs

With warmup data files removed, all warmup prompts now run with
`has_warmup_data=false` — bare workflow JSON, no conditioning images.
This produces different model loading behavior per pool:

**fp8-critical pool (warmup workflow: `t2i-qwen`):**
Warmup loaded the full model stack: CLIP (7.9 GB) → UNET fp8
(19.5 GB) → VAE (242 MB). Total warmup time: 86-89 seconds per pod.
With `--highvram`, these models should remain resident for subsequent
real jobs. However, secondary models used by other fp8 workflows
(ControlNet Union, BiRefNet, UpscaleModel) are NOT loaded by warmup
and will incur a one-time load on their first real job.

**bf16-critical pool (warmup workflow: `edit-qwen`):**
Warmup completed in ~6 seconds per pod, loading only VAE (242 MB).
**The 39 GB bf16 UNET and 7.9 GB CLIP were NOT loaded.** The
`edit-qwen` workflow without a conditioning image takes a fast
path through ComfyUI that skips the primary model — it returns an
error/empty output without loading the UNET. The warmup "succeeded"
but did not achieve model pre-loading.

The first real job on each bf16 pod will pay the full UNET + CLIP
load cost (~100-120 seconds). With `--highvram`, subsequent jobs
should find the model resident. This is acceptable for now but
confirms that multi-workflow warmup (TC-017-10) and warmup data
with real inputs are important for production latency.

**flux-standard pool (warmup workflow: `flux-lora`):**
Warmup loaded the Flux UNET in 281 seconds (expected — Flux1-dev is
~12 GB and this is the first load from PVC to GPU). A second warmup
ran after a DNS polling gap re-discovered the pod, completing in
0.4 seconds (model already resident from first warmup — confirms
`--highvram` is keeping the model in VRAM).

### Deployment incident: warmup file caused zero pools

The initial deployment with the new dispatcher image (containing the
pool policy code changes) failed because `t2i-qwen.warmup.json` was
still in the ConfigMap. The fingerprinter parsed it as a workflow,
failed, and returned an empty workflow map. With zero workflows, the
optimized policy produced zero pools, and the reconciler deleted all
existing pool Deployments and Services.

Timeline:
- 07:10:44 — Dispatcher started, fingerprinting failed on
  `t2i-qwen.warmup` → empty map → deleted 3 pools + 3 services
- 07:23:46 — Hot-reload picked up the ConfigMap fix → recreated all
  3 pools → pods scheduled and started

The fix (excluding `.warmup.json` from `LoadWorkflows()`) prevents
recurrence. This also highlights that the fingerprinter's fail-fast
behavior on a single bad file (returning an empty map for ALL
workflows) is overly aggressive — a future improvement would skip
the bad file and continue fingerprinting the rest.

## Future Directions

### Automated VRAM profiling

A profiling mode that:
1. Deploys a single-pod pool per workflow on a target GPU type
2. Runs representative prompts with DCGM monitoring
3. Records peak VRAM, model load time, and inference time
4. Writes results back to `.meta.json` or a separate profile file
5. Uses the profile data to inform pool grouping decisions

This could be a `profile` command in the `evals/` harness, an Argo workflow, or a
dispatcher endpoint that runs on-demand.

### Cost-aware pool optimization

Given:
- Measured VRAM per model (from profiling)
- Model overlap graph (from fingerprinting)
- GPU budget (N GPUs available)
- Workflow frequency distribution (from dispatcher metrics)

Solve: assignment of workflows to N pools that minimizes expected
model swap cost, weighted by workflow frequency. This is a variant of
the weighted graph partitioning problem. Heuristic solutions (greedy
assignment, simulated annealing) are practical for our scale (~11
workflows).

### Dynamic pool rebalancing

Periodically re-evaluate pool assignments based on:
- Observed model swap frequency (from dispatcher metrics)
- Actual VRAM usage (from DCGM)
- Changes in workflow set (new workflows deployed)
- Changes in GPU fleet (nodes added/removed)

## Tasks

### Critical — ComfyUI memory mode (highest ROI)

- **TC-017-01** (done): Add `--highvram` to fp8 pool entrypoint. Effort: S
  Expected impact: eliminates 30-45s UNET reload per prompt on fp8
  pods. VRAM budget verified: 31.5 GB used of 46 GB available.
  Change: `entrypoint.sh` or per-pool args in `resources.go`.

- **TC-017-02**: Investigate bf16 pool memory strategy. Effort: M
  The bf16 UNET (39 GB) + CLIP (7.9 GB) exceeds L40S capacity.
  Options: (a) `--highvram` with `--reserve-vram` tuned to force
  CLIP offload, (b) stay on NORMAL_VRAM and accept reload penalty,
  (c) move bf16 workflows to a larger GPU (H100 80 GB).
  Requires DCGM-monitored test runs to evaluate each option.

- **TC-017-03** (done; baked into the image): Pre-cache BiRefNet model in container image or PVC
  model sync. Effort: S. Currently downloaded from the internet on
  first `t2i-cutout` job (~6s penalty).

- **TC-017-04** (done; v0.20.1): Evaluate upgrading from ComfyUI v0.16.3 to v0.18+.
  Effort: M. v0.18.0 includes `comfy-aimdo 0.2.12` with improved RAM
  pressure strategies. May change optimal flag configuration.

### Observability (required for further optimization)

- **TC-017-05** (not done at the snapshot): Surface `pod_ip`, `pool`, `gpu_type`, and timing
  breakdown in Job API response and logs. Effort: M.
  Originally scoped as "add `pod_ip` and `queue_ms` to job completion
  log" (S). Expanded after the GPU migration write-up
  revealed that the log-only approach is insufficient — external
  consumers (the `evals/` harness) need these fields in the Job response to
  record per-cell diagnostics. Scope:
  (a) Add `pod_ip`, `pool`, `gpu_type` to the Job completion response.
  (b) Add `queue_wait_ms` and `execute_ms` timing breakdown.
  (c) Add `pod_ip`, `pool`, `queue_ms` to the INFO-level job
      completion log (original scope, see 015 §Tier 1).
  (d) Add `pool` label to `dispatcher_job_duration_seconds` histogram
      for cross-pool latency comparison in dashboards.
  This is the single highest-leverage observability change — it
  unblocks TC-017-14, TC-017-15, and most dashboard improvements.

- **TC-017-06**: Controlled warmup + `--highvram` verification test.
  Effort: M. Deploy fp8 pod with `--highvram`, monitor DCGM at 1s
  resolution, run one job per workflow serially, verify no UNET
  reload occurs. Compare timing to current NORMAL_VRAM baseline.

- **TC-017-07**: Investigate ComfyUI node execution cache behavior and
  its impact on eval timing data. Effort: S

### Pool strategy improvements

- **TC-017-08** (done): Implement `per-workflow` pool policy. Effort: S
- **TC-017-09** (done): Add `pool` field to `WorkflowResources` /
  `WorkflowManifest`. Implement `manual` pool policy. Effort: M
- **TC-017-10** (not done at the snapshot): Multi-workflow warmup — run all pool workflows on pod
  discovery, not just one. Effort: M

### Dashboards and eval harness (identified 2026-04-30)

- **TC-017-14**: Evals harness: capture `pod_ip`, `pool`, `gpu_type`,
  and timing breakdown per cell. Effort: S (once TC-017-05 ships).
  Record in `Cell.Metadata`, display in report per-cell details.
  Also: capture full `JobError` struct for failed cells instead of
  flat "job status timeout" string.

- **TC-017-15**: Evals harness: add per-cell Grafana Explore deep
  links. Effort: S. Generate URLs from `submitted_at`/`completed_at`
  time window with pod filter. Include in report HTML and MLflow tags.

- **TC-017-16**: Dashboard: add pod→node→GPU-type mapping table to
  comfyui-pool-health. Effort: S. Join `kube_pod_info` with
  `kube_node_labels{nvidia.com/gpu.product}`. Would have immediately
  answered "which GPU type is each pool pod on" during the GPU
  migration.

- **TC-017-17**: Dashboard: add OOM event visibility to
  comfyui-pool-health. Effort: S. Stat panel for
  `container_oom_events_total`, Loki panel for ComfyUI
  `Got an OOM` log lines, and model loading frequency via
  `count_over_time({container="comfyui"} |= "Loading model" [5m])`.

- **TC-017-18**: Dashboard: add GPU model name to VRAM panel legends
  and cross-pool latency comparison. Effort: S-M. Add `modelName`
  DCGM label to VRAM legendFormat. Cross-pool latency needs `pool`
  label on `dispatcher_job_duration_seconds` (blocked by TC-017-05d).

### Follow-up (next cycle)

- **TC-017-11**: Manual pool assignment for current workflows using
  observed data. Test with the baseline eval sweep. Effort: S
- **TC-017-12**: Replace meta.json VRAM estimates with DCGM-measured
  values. Effort: S
- **TC-017-13**: Design automated VRAM profiling workflow. Effort: L

## Questions

### OPEN: Should manual pool names be validated?

If two workflows declare different `pool_class` values but the same
`pool` name, the Deployment can only carry one KAI queue label. Options:
- Reject the configuration (fail-fast)
- Use the highest priority class (same as `single` policy)
- Append pool_class to the pool name automatically

### OPEN: How should warmup interact with per-workflow pools?

In `per-workflow` mode, each pool has exactly one workflow, so warmup
is trivially correct. But warming up 11 single-workflow pools means
11 warmup prompts per pod — is the startup delay acceptable?

### RESOLVED: What exactly does warmup achieve in practice?

Warmup runs a ComfyUI prompt, which loads models into VRAM. However,
in the default `NORMAL_VRAM` mode, **ComfyUI offloads models back to
CPU after the prompt completes.** This means warmup loads models, they
are used for the warmup inference, and then they are offloaded — so
the next real job pays the full reload cost anyway.

Warmup is only effective in combination with `--highvram` (which keeps
models resident) or if a real job arrives before ComfyUI finishes
offloading (a race condition, not a reliable strategy).

This explains why we observed 50s "slow" jobs even after warmup had
"succeeded" — the warmup loaded and then unloaded the models.

### RESOLVED: ComfyUI's model residency behavior

Confirmed via Loki pod logs: ComfyUI in `NORMAL_VRAM` mode reloads
the UNET on nearly every prompt, even on the same pod with 14+ GB of
free VRAM. The `LOAD:QwenImage` event appears for most prompts.

The bf16 pods show 40-43 GB usage because the bf16 UNET alone is
38,968 MB. With CLIP at 7,910 MB, the total (47 GB) exceeds the L40S
capacity (46 GB), so ComfyUI must evict CLIP to run inference, then
reload it for the next prompt. This is an inherent VRAM budget
constraint for this checkpoint on this GPU — no amount of flag tuning
will make both fit simultaneously.

### RESOLVED: Per-pool ComfyUI launch flags

Different pools may need different memory flags. The fp8 pool can use
`--highvram` safely; the bf16 pool cannot. The dispatcher currently
passes a single `COMFYUI_MODE=api` env var to all pools. We need a
mechanism to pass per-pool ComfyUI args — either via the pool-config
ConfigMap, per-pool env vars in the Deployment spec, or a per-pool
entrypoint override.

**Resolution (2026-04-29):** Both pools moved to 97 GB GPUs (RTX PRO
6000), where `--highvram` is safe for both fp8 and bf16. The per-pool flag
mechanism is no longer blocking, but remains a useful future feature
if the GPU mix diversifies again. (The ComfyUI image now reads
`COMFYUI_EXTRA_ARGS`, defaulting to `--highvram`.)

## Observations: Moving to a Newer GPU Generation (late April 2026)

Full write-up: [rca-2026-04-29-gpu-fleet-migration.md](rca-2026-04-29-gpu-fleet-migration.md)

### Summary

The pools moved from a mix of A100-40GB and L40S-46GB nodes to RTX PRO
6000 nodes (97 GB VRAM). Three eval runs exposed cascading VRAM issues:

1. **A100-40GB OOMs fp8 ControlNet workflows under --highvram** (12/27
   cells failed). Model stack fits (~31 GB) but LoRA patching plus
   inference activations exceed 40 GB. The VRAM budget in §"VRAM budget
   feasibility for --highvram" did not account for LoRA patching memory.

2. **L40S-46GB also OOMs fp8 ControlNet+LoRA under --highvram.** Same
   failure mode. The 14.5 GB headroom cited above is insufficient —
   LoRA patches across hundreds of transformer blocks consume more than
   estimated.

3. **A single pool on one 97 GB GPU (73 GB of models) causes 90-250s
   latencies** from PyTorch CUDA allocator fragmentation during
   cross-checkpoint UNET swaps. Excess total VRAM does not prevent
   fragmentation-induced reload cycles.

4. **torchvision cu129 lacks sm_120 CUDA kernels** for compiled ops
   like `deform_conv2d`. BiRefNet (used by `t2i-cutout`) fails
   deterministically on RTX PRO 6000. Fix: switch to cu130 wheels
   (the ComfyUI image now installs PyTorch cu130).

### State at the end of the migration (2026-04-30)

- `policy: optimized`, 2 pools, both targeting the 97 GB GPUs via `peak_vram_mib: 49,408`
- Critical pool replicas bumped to 2 (validates multi-pod dispatcher features)
- cu130 container image pending deployment (fixes BiRefNet on the 97 GB GPUs)
- Last eval run: 24/27 completed (3 failures = BiRefNet CUDA arch only)

This was the state on 2026-04-30. On 2026-06-18 the production pool policy was set to `none` and all pools were drained (d3d8889).

### Impact on 017 tasks

- **TC-017-01** (--highvram on fp8): Done, but VRAM budget assessment
  needs revision — LoRA patching memory is significant and not captured
  in the model-size-only calculation.
- **TC-017-02** (bf16 memory strategy): Resolved by moving to 97 GB GPUs.
  --highvram works there. L40S is no longer the target GPU.
- **TC-017-06** (warmup + --highvram verification): Still needed.
  Warmup runs with `has_warmup_data=false` and only loads VAE for bf16.
  First real job still pays full UNET load (~100s). Multi-workflow
  warmup (TC-017-10) remains important.