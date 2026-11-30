# imgevals design

This note explains the model behind `imgevals`: the vocabulary, how cells are
identified and cached, where results are stored, and how a run maps onto
MLflow. The [README](../README.md) covers usage and configuration.

## Vocabulary

| Term | Meaning |
|---|---|
| **Entry** | One image-generation request: normalized fields (`prompt`, `negative_prompt`, `width`, `height`, `seed`, `input_images`, `labels`), an optional `native` block (an exact ComfyUI request: workflow name plus node-ID inputs), and optional reference outputs. |
| **Eval set** | A versioned list of entries with an ID. It comes from a **source**: a YAML file, or the dispatcher's event stream (a *harvested* set). |
| **Provider** | One block in a sweep: an `id`, a backend `type`, a display `label` and type-specific `params`. Each provider is one column of the report. |
| **Backend** | The code behind a provider type. It turns one entry plus a per-cell config (seed override, input image bytes) into one image. |
| **Sweep** | A YAML file naming an eval set, a list of providers and an optional list of seeds. |
| **Cell** | One (entry, provider, seed) combination: the unit of work, caching and review. |
| **Run** | One execution of a sweep. It has an ID, a directory and (optionally) an MLflow parent run. |
| **Report** | The run rendered as a table: one row per entry, an input column and a reference column when the entry has them, then one column per provider. |
| **Scorer** | Not built. A function from a cell's output (and the entry) to a number. The data model leaves room for one; today a human is the scorer. |

### Entries: normalized fields and native requests

The two halves of an entry serve two kinds of provider.

- Prompt-level providers (`openai-images`, and `comfyui-jobs` with an inputs
  template) read the normalized fields. Any entry with a prompt works with
  them, whatever produced it.
- Exact replay (`comfyui-jobs` without a template) resubmits the `native`
  block. This answers "what does the same request produce now?", for example
  after a model, node or workflow update.

A harvested entry has both: the native block is the captured request, and the
normalized fields are read out of it with a per-workflow field map. A
hand-written entry usually has only the normalized fields.

### Skip versus fail

A backend returns an error wrapping `backend.ErrSkip` when an entry does not
fit it: no prompt for a prompt-level provider, no native block for exact
replay, a template placeholder the entry cannot fill. The cell is recorded as
`skipped` with a reason, and the sweep continues. Any other error marks the cell
`failed`. Neither stops the run; both are visible in the report.

## Cell IDs and caching

A cell ID is a SHA-256 over a fixed-order JSON object:

```
cell_id = sha256(json{
  eval_set_id, eval_set_version,
  entry_id, entry_digest,
  provider_id, provider_block_hash,
  seed                      # null when the entry's own seed is used
})

entry_digest        = sha256(json{prompt, negative_prompt, width, height, seed,
                                  input_images: ["<filename>:<sha256>", ...],
                                  native})
provider_block_hash = sha256(json{type, fake (only when true), params})
```

`params` are hashed after decoding and defaulting, so formatting changes to the
YAML do not matter, but any change of value does. Map keys are sorted by the
JSON encoder, which keeps the hash stable.

What is deliberately **not** in the ID:

- **The provider label.** It is a caption. Renaming a column keeps its cache.
- **Labels and provenance of an entry.** They do not change what is generated.
- **The server.** The dispatcher URL, API keys and the deployed workflow's
  version are not known to the cell. A redeployed workflow under an unchanged
  sweep is a cache hit against the old outputs. Use `--no-cache`, change the
  provider `id`, or bump the eval set version to regenerate. Recording the
  dispatcher's `workflow_sha256` per cell and warning on a mismatch is listed
  as future work.

The `fake` flag is part of the provider hash so a dry run's placeholder images
are never served as cache hits for a live provider.

### Cache lookup

Before running a cell, the runner tries, in order:

1. **The local run store.** Any earlier run under the same runs directory that
   holds a `completed` or `cached` cell with this ID and an `output.png`.
2. **MLflow**, when configured. The most recent run tagged `cell_id=<id>` in
   status `FINISHED`. Its `output.local_path` param is used if the file exists
   on this machine, otherwise its `output.s3_uri` param is fetched from S3.

A hit is copied into the current run's directory with status `cached`, keeping
the original latency, so every run directory is complete on its own. A miss
generates the cell.

Consequences:

- **Resume.** Re-running with the same `--run-id` serves the finished cells of
  that run and generates the rest.
- **Partial invalidation.** Editing one entry of a file eval set changes that
  entry's digest, so only its cells regenerate.
- **Cross-machine reuse.** With MLflow plus an S3 mirror, a sweep run on one
  machine is a cache for the same sweep on another.

## Store layout

Eval sets (harvested, or anything written with `store.LocalSetStore`):

```
<work-dir>/eval-sets/<set-id>/
  manifest.yaml                       id, version, source, entry list, stats
  entries/<entry-id>/
    entry.yaml
    reference/<index>.png             e.g. the captured job's output
    input/<index><ext>                input images
```

File eval sets are read straight from their YAML into memory and are not
copied into the store.

Runs:

```
<runs-dir>/<run-id>/
  run.yaml                            sweep name, eval set, providers (type, params, block hash), seeds, stats
  run.log
  cells/<cell-id>/
    meta.yaml                         Cell: status, entry digest, provider, seed, timings, metadata, skip reason or error
    output.png
    input.png                         first input image of the entry, for single-cell review
  report/
    report.html                       images inlined as base64; works offline
    report_thin.html                  images as MLflow artifact URLs; written only with MLflow
    report.txt
    cells_summary.json                {columns, data}: MLflow's table format
```

With `--store s3://bucket/prefix`, a `CompositeStore` writes everything to the
local directory first (that write must succeed) and then mirrors it to
`s3://bucket/prefix/<run-id>/...` (best effort, failures logged). Reads go to
local first and fall back to S3, back-filling local copies of outputs.

Write ordering inside a cell: the output and `meta.yaml` are written before
the cell's MLflow run is finalized, so an MLflow run marked `FINISHED` always
points at bytes that exist.

## Dispatcher events

The `dispatcher-events` source reads event envelopes whose `source` is
`comfyui-dispatcher` and groups them by `job_id`. It reads them from one of
three locations:

- **The dispatcher's Redis stream** (`redis://` or `rediss://`, stream
  `jobs:events` by default). The dispatcher writes each event with
  `XADD jobs:events MAXLEN ~ 100000 * job_id=... event_type=... data=<envelope>`.
  The source converts `--from` and `--to` to stream IDs (millisecond
  timestamps), reads the range with `XRANGE` in pages of 1,000, and parses
  each entry's `data` field. Stream IDs carry the `XADD` time, which trails the
  envelope timestamp slightly, so the read runs one minute past the window
  end and the envelope timestamp decides membership.
- **NDJSON in S3** under `<prefix>/YYYY/MM/DD/`, one envelope per line.
- **NDJSON in a local directory**, searched recursively for `*.ndjson`.

The envelope is the same JSON in all three, and the stitching below is shared.
The stream is capped at about 100,000 events, so it holds recent traffic only.
Keeping history takes a scheduled harvest, or a stream processor that copies
the stream to object storage as NDJSON. This repository does not ship such a
processor, so the NDJSON locations have no producer out of the box.

| Event | Used for |
|---|---|
| `comfyui/job_submitted` | Native inputs; submit time. |
| `comfyui/job_inputs_captured` | Input images: client filename, stored filename, URI, size, content type. |
| `comfyui/job_outputs_captured` | Output images; the first becomes the reference. |
| `comfyui/job_completed` | Terminal success; completion time. |
| `comfyui/job_failed`, `job_timeout`, `job_cancelled` | Terminal failure: the job is not replayable. |

Common envelope fields `workflow`, `workflow_sha256`, `labels` and
`effective_seed` fill the entry's native block, labels and seed. A job becomes
an entry when it completed, its inputs were captured, and it has at least one
output. Entries are ordered by completion time. The entry ID is the job ID.

## MLflow mapping

MLflow is optional. When `MLFLOW_TRACKING_URI` is set, the tracker writes
through a small REST client (`internal/mlflow`, standard library only). Every
MLflow call is best effort: a failure is logged, and a failure during setup
turns MLflow off for the rest of the run. Local results are the source of
truth.

| imgevals | MLflow |
|---|---|
| Sweep `mlflow.experiment` | Experiment (created if missing; default `imgevals/<sweep name>`). |
| Run | Parent run named after the run ID. Tags `run.type=sweep`, `sweep.id`, `sweep.name`, `eval_set.id`, `eval_set.version`, `harness_sha`, `providers`; `mlflow.note.content` holds a summary; params `provider.<i>.id` and `provider.<i>.label`. |
| Eval set | Dataset input on the parent run, context `eval`. Digest: `sha256(manifest || sorted(entry_id, entry_digest))`, truncated to 32 hex characters, with volatile manifest fields (creation time, source URI, stats) removed first. Content-identical sets on different machines share a digest, so MLflow groups their runs. |
| Cell | Child run (tag `mlflow.parentRunId`) named `<entry>/<provider>`. Tags `run.type=cell`, `sweep.id`, `cell_id`, `entry_id`, `provider`, `provider.id`, `provider.type`, `seed`. Params `output.sha256`, `output.local_path`, `output.s3_uri`, `output.provider_job_id`, `output.latency_ms`. Metric `latency_ms`. Artifacts `output.png`, `meta.yaml`, `input.png`. Status `FINISHED`, or `FAILED` for failed cells. |
| Progress | Parent metrics `cells.progress` and `cell_latency_ms`, one step per finished cell. |
| Run totals | Parent metrics `cells.total`, `cells.completed`, `cells.cached`, `cells.failed`, `cells.skipped`, `duration_ms`, and `cells.provider.<id>.{completed,cached,failed,latency_ms.mean}`. |
| Reports | Parent artifacts `run.yaml`, `report.txt`, `report.html` (the thin variant), `cells_summary.json`, `sweep_config.yaml`, plus `references/<entry>.png` and `inputs/<entry>.png` that the thin report points at. With an S3 mirror, tag `report.s3_uri` points at the self-contained report. |

The cell-level `cell_id` tag is what the MLflow cache lookup searches. Tags are
also a light review channel: a reviewer can tag cell runs in the MLflow UI and
filter on them later.

Artifacts are uploaded through the tracking server's artifact proxy
(`PUT /api/2.0/mlflow-artifacts/artifacts/...`), which needs a server started
with `--serve-artifacts`. Uploads are buffered with an explicit
`Content-Length`, since a chunked upload can be stored as an empty file.

## Invariants

- Every planned cell gets a `meta.yaml`, whatever its outcome, so the report
  accounts for every cell.
- A cell ID depends only on the inputs listed above. The same sweep over the
  same eval set produces the same IDs on any machine.
- Local writes are required; S3 and MLflow writes are best effort.
- A run directory never depends on another run directory: cache hits are
  copied in.
- The report is generated from the run store and the eval set alone, so it can
  be regenerated after the fact.
