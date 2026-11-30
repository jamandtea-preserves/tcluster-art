# imgevals

`imgevals` replays image-generation requests across ComfyUI workflows and
OpenAI-compatible image endpoints, and writes a cached side-by-side report. It
logs to MLflow if you run one.

The requests come from a hand-written eval set (a YAML file of prompts, sizes,
seeds and optional input images) or from real traffic: the platform
dispatcher's event stream records every job's inputs and outputs, and
`imgevals harvest` turns a time window of it into an eval set.

It is a tool for **human side-by-side review**, not a benchmark. Nothing in it
scores images yet. It answers "what does my workflow change look like on the
prompts I care about?" by putting the outputs next to each other, one column
per provider, one row per prompt.

What it does well:

- **Deterministic cell IDs as the cache key.** Every (entry, provider, seed)
  cell has an ID derived from its inputs. Re-running a sweep reuses finished
  cells, an interrupted sweep resumes for free, and editing one prompt
  regenerates only that prompt's cells.
- **Providers as columns.** Each provider block is one column. A provider can
  skip a cell it cannot run (no prompt, no native request) without failing
  the sweep.
- **Local first.** Results go to a local directory. S3 mirroring and MLflow are
  opt-in.
- **Two reports from one template.** A self-contained HTML report with images
  inlined, and (with MLflow) a small one that loads images from MLflow.

## Quickstart: the dry run

The dry run swaps every provider for an offline fake that returns small
placeholder PNGs. It needs Go 1.26 and nothing else: no network, no GPU, no
credentials.

```sh
cd evals
go run ./cmd/imgevals run examples/dry-run.yaml
```

The output ends with the report path:

```
Run complete: run-20260114-101500
  cells=30 completed=30 cached=0 failed=0 skipped=0
  report: work/runs/run-20260114-101500/report/report.html
```

Open `report.html` in a browser. Each row is one entry of
[`examples/eval-set.yaml`](examples/eval-set.yaml); the columns are the three
providers of [`examples/dry-run.yaml`](examples/dry-run.yaml). Entries with a
sketch input show it in an extra "Input" column.

Run the same command again: every cell is served from the local cache
(`cached=30`).

To build a binary instead:

```sh
go build -o bin/imgevals ./cmd/imgevals
```

## Running against real providers

[`examples/compare.yaml`](examples/compare.yaml) compares two dispatcher
workflows with a hosted model:

```sh
export DISPATCHER_URL=http://localhost:8080   # the platform dispatcher
export OPENAI_API_KEY=...                     # for the hosted column
imgevals run examples/compare.yaml
```

The node IDs in its input templates follow ComfyUI's default text-to-image
graph. Change them to match the workflows your dispatcher serves. Add `--fake`
to any run to check a config offline first.

## Replaying real traffic

The dispatcher appends every job event (`comfyui/job_submitted`,
`comfyui/job_inputs_captured`, `comfyui/job_outputs_captured`,
`comfyui/job_completed`, ...) to the Redis stream `jobs:events`, with the
event's JSON envelope in the entry's `data` field. `harvest` reads a time
window of that stream, stitches each completed job's events together,
downloads its input and output images, and saves the result as an eval set:

```sh
imgevals harvest \
  --events redis://redis.example.svc:6379/0 \
  --from 24h \
  --workflows text-to-image \
  --fields fields.yaml \
  --set-id replay-recent
```

The Redis location has the form
`redis://[user:pass@]host:port[/db][?stream=jobs:events]`; use `rediss://` for
TLS. The stream defaults to `jobs:events`, and `REDIS_PASSWORD` supplies the
password when the URL has none. The harvest pages through the window with
`XRANGE` and never writes to Redis. Passwords are removed from the source URI
recorded on the eval set.

The dispatcher caps the stream at about 100,000 events (`MAXLEN ~ 100000`), so
a Redis harvest covers recent traffic only. To keep history, run `harvest` on a
schedule (for example a daily CronJob with `--from 24h`), or ship the stream to
object storage with a stream processor that writes each envelope as one NDJSON
line under `<prefix>/YYYY/MM/DD/`. `--events` reads those archives too: an
`s3://bucket/prefix` location, or a local directory searched recursively for
`*.ndjson`. Nothing in this repository ships the stream to object storage.

`--blobs-dir` reads `s3://` image URIs from a local mirror instead of S3.

Each harvested entry keeps the job's exact request as its `native` block, so a
`comfyui-jobs` provider can replay it byte for byte. The job's output becomes
the entry's reference image, shown in a "Reference" column. The `--fields` file
says where each workflow keeps its prompt, size and seed, so prompt-only
providers (such as `openai-images`) can run harvested entries too:

```yaml
# fields.yaml: workflow name -> "node.field" references; "*" is the default
text-to-image: {prompt: "6.text", negative_prompt: "7.text", width: "5.width", height: "5.height", seed: "3.seed"}
"*": {prompt: "6.text"}
```

Then point a sweep at the set:

```yaml
eval_set:
  source: dispatcher-events
  id: replay-2026-01-14
providers:
  - id: current
    type: comfyui-jobs          # no params: exact native replay
  - id: candidate
    type: comfyui-jobs
    params: {workflow: text-to-image-v2}   # same node IDs, new workflow
```

Harvested labels are copied verbatim from the dispatcher's events. If your
clients put user or session identifiers in job labels, those identifiers end up
in the eval set and, with MLflow, in run artifacts. Review a harvested set
before sharing it.

## Config reference

### Sweep file

| Key | Required | Meaning |
|---|---|---|
| `schema_version` | yes | Must be `1`. |
| `name` | yes | Sweep name; recorded on the run. |
| `description` | no | Free text; shown in MLflow. |
| `eval_set` | yes | Which entries to run; see below. |
| `providers` | yes | The report's columns, in order; see below. |
| `seeds` | no | Empty: each entry uses its own seed. Listed: one cell per entry, provider and seed, the listed seed overriding the entry's. |
| `mlflow.experiment` | no | MLflow experiment name. Default `imgevals/<name>`. Used only when `MLFLOW_TRACKING_URI` is set. |
| `output.dir` | no | Local directory for runs. Default `<work-dir>/runs`. |

Unknown keys are rejected at every level. Relative paths resolve against the
sweep file's directory.

### `eval_set`

| Key | Source | Meaning |
|---|---|---|
| `source` | both | `file` or `dispatcher-events`. |
| `limit` | both | Use only the first N entries (0 = all). |
| `path` | file | The eval set YAML. |
| `id` | dispatcher-events | A harvested set under `<work-dir>/eval-sets/`. |
| `events`, `blobs_dir`, `from`, `to`, `workflows`, `fields` | dispatcher-events | Optional. When the set is not harvested yet, the run harvests it first with these settings (same meaning as the `harvest` flags). |

### Eval set file

```yaml
id: example-prompts         # letters, digits, '.', '_', '-'
version: 1                  # default 1
description: ...
entries:
  - id: red-bicycle
    prompt: a red bicycle leaning on a brick wall
    negative_prompt: blurry, low quality
    width: 1024             # width and height together, or neither
    height: 1024
    seed: 101
    input_images: [images/sketch.png]   # relative to this file
    reference_image: images/expected.png
    labels: {category: still-life}
    native:                 # optional exact ComfyUI request
      workflow: text-to-image
      inputs: {"6": {text: "a red bicycle leaning on a brick wall"}}
```

Each entry needs a `prompt` or a `native` block.

### Providers

Every provider block has the same shape:

| Key | Meaning |
|---|---|
| `id` | Unique, stable identifier. Part of every cell ID, so renaming it regenerates the column. |
| `type` | `comfyui-jobs` or `openai-images`. |
| `label` | Column caption. Defaults to `id`. Changing it keeps the cache. |
| `fake` | `true` uses the type's offline fake. |
| `params` | Type-specific settings, below. Unknown keys are rejected. |

Changing any param regenerates that provider's cells.

#### `comfyui-jobs`

Submits jobs to the dispatcher's `/v1/jobs` API, polls them, and fetches the
first output. The endpoint is `DISPATCHER_URL`; `DISPATCHER_API_KEY`, when set,
is sent as `X-API-Key`.

Without `inputs`, the provider replays each entry's `native` block exactly
(entries without one are skipped). With `inputs`, it builds each request from
the entry's normalized fields:

| Param | Meaning |
|---|---|
| `workflow` | Target workflow. Required with `inputs`; in native mode it overrides the entry's workflow (the target must use the same node IDs). |
| `inputs` | Node-ID-keyed input template. Placeholders: `{{prompt}}`, `{{negative_prompt}}`, `{{width}}`, `{{height}}`, `{{seed}}`, `{{input_image}}` (or `{{input_image.N}}`). A value that is only a placeholder gets the typed value (numbers stay numbers; an input image becomes the dispatcher's `{"$file": ...}` reference and is uploaded with the job). Placeholders inside longer strings are substituted as text. A placeholder the entry cannot fill skips the cell. |
| `seed_fields` | Native mode: input fields a sweep seed overrides. Default `[seed, noise_seed]`. |
| `labels` | Extra job labels, merged over the entry's. |
| `deadline_seconds` | Passed to the dispatcher as the job deadline. |

#### `openai-images`

Calls `POST /v1/images/generations`, or `POST /v1/images/edits` (multipart,
first input image as `image`) when the entry has an input image. It decodes
`b64_json` or downloads `url` responses. Entries without a prompt are skipped.
This covers OpenAI, the dispatcher's own OpenAI-compatible endpoints (where the
model is a workflow name), and other compatible servers.

| Param | Default | Meaning |
|---|---|---|
| `base_url` | `https://api.openai.com/v1` | API base, with or without `/v1`. |
| `api_key_env` | `OPENAI_API_KEY` | Environment variable with the key, sent as a bearer token. Empty variable: no auth header. |
| `model` | (required) | Model name. |
| `size` | `auto` | `auto` sends the entry's `WxH` (omitted if the entry has no size); anything else is sent as is. |
| `quality` | | Passed through when set. |
| `response_format` | | Passed through when set (`b64_json` or `url`). |
| `seed_param` | | Send the seed under this field name or dotted path. OpenAI has no seed; the dispatcher reads `extra_body.seed`. |
| `negative_prompt_param` | | Send the entry's negative prompt under this field name or dotted path. The dispatcher reads `extra_body.negative_prompt`. |
| `extra_body` | | Fields merged into the top level of the request body (form fields for edits). The dispatcher reads workflow extras from a nested `extra_body` key, so for it write `extra_body: {extra_body: {steps: 20}}`. |
| `timeout_seconds` | `300` | Per-request timeout. |

### Environment

| Variable | Used for |
|---|---|
| `DISPATCHER_URL` | Base URL of the dispatcher, for live `comfyui-jobs` providers. |
| `DISPATCHER_API_KEY` | Optional key, sent as `X-API-Key`. |
| `OPENAI_API_KEY` (or each provider's `api_key_env`) | Keys for `openai-images` providers. |
| `MLFLOW_TRACKING_URI` | Turns on MLflow logging. |
| `REDIS_PASSWORD` | Password for a `redis://` or `rediss://` event location without one in the URL. |
| AWS SDK variables (`AWS_PROFILE`, `AWS_REGION`, ...) | Only for `s3://` event locations, `s3://` image URIs without `--blobs-dir`, and `--store`. |

### Commands

`imgevals run [flags] <sweep.yaml>`

| Flag | Default | Meaning |
|---|---|---|
| `--work-dir` | `./work` | Holds `eval-sets/` and `runs/`. |
| `--run-id` | `run-<timestamp>` | Reuse a run ID to resume an interrupted run in place. |
| `--concurrency` | `4` | Cells generated in parallel. |
| `--store` | | `s3://bucket/prefix`: mirror the run to S3 as well. |
| `--fake` | `false` | Use every provider's fake. |
| `--no-cache` | `false` | Regenerate every cell. |
| `--poll-interval` | `2s` | Dispatcher job poll interval. |

`imgevals harvest --events <redis://host:port | s3://bucket/prefix | dir> --from <time> [flags]`

| Flag | Meaning |
|---|---|
| `--to` | End of the window (default: now). Times accept RFC3339, `YYYY-MM-DD`, `today`, or a duration ago such as `24h`. |
| `--workflows` | Comma-separated workflow filter. |
| `--fields` | Field map YAML (see above). |
| `--blobs-dir` | Local mirror for `s3://` image URIs, laid out `<dir>/<bucket>/<key>`. |
| `--set-id` | Eval set ID (default `harvest-<timestamp>`). |
| `--work-dir` | Same as for `run`. |

## Outputs

```
work/
  eval-sets/<set-id>/          harvested sets
  runs/<run-id>/
    run.yaml                   sweep, providers (with params), stats
    run.log
    cells/<cell-id>/
      meta.yaml                status, timings, provider metadata, skip reason or error
      output.png
      input.png                the entry's first input image, if any
    report/
      report.html              self-contained, images inlined
      report.txt               one line per entry
      cells_summary.json       one row per cell, in MLflow's table format
      report_thin.html         MLflow artifact URLs (only with MLflow)
```

Before generating a cell, the runner looks for a finished cell with the same ID
in earlier runs under the same runs directory, then (with MLflow) in MLflow.
A hit is copied into the new run, so every run directory is complete on its
own. See [`docs/design.md`](docs/design.md) for what goes into a cell ID.

With `--store s3://bucket/prefix`, every write also goes to S3 under the same
layout. Local writes must succeed; S3 writes are best effort and logged.

With `MLFLOW_TRACKING_URI` set, each run becomes an MLflow parent run with one
nested run per cell (tags, params, latency metric, `output.png` artifact), the
eval set is logged as a dataset input, and the reports are uploaded to the
parent run. Artifact upload uses the tracking server's artifact proxy, so run
the server with `--serve-artifacts`. MLflow is never required: without it,
everything above still works locally.

## Code layout

| Path | What |
|---|---|
| `cmd/imgevals` | The binary. |
| `internal/cli` | Commands and wiring from flags and environment. |
| `internal/sweep` | Sweep config loading and validation. |
| `internal/source` | Eval set sources: `file` and `dispatcher-events`. |
| `internal/entry` | Entry and eval set types, entry digest. |
| `internal/store` | Local and in-memory eval set stores. |
| `internal/backend` | The provider interface; `comfyui` (`comfyui-jobs`) and `openai` (`openai-images`) with fakes. |
| `internal/run` | Orchestrator: cells, cache, run stores (local, S3, composite), MLflow tracker, report assembly. |
| `internal/mlflow` | A small MLflow REST client (standard library only). |
| `internal/report` | HTML and text rendering. |
| `internal/imgutil` | Placeholder PNGs for fakes; image dimensions. |
| `examples` | Eval set and sweeps. |
| `testdata` | A harvested-format set and a dispatcher event stream with images, for tests. |

Run the checks with `go vet ./... && go test ./...`. Tests run offline.

## What's next

These are not built yet:

- **Workflow re-targeting through `.meta.json`.** The platform describes each
  workflow's prompt, size and seed fields in its `.meta.json` (served at
  `GET /workflows/{name}/meta`). A `comfyui-workflow` provider could read that
  to write any entry into any workflow, replacing hand-written `inputs`
  templates and harvest field maps.
- **Chained cells.** Feed one cell's output into another cell as an input image
  (generate, then edit).
- **Automated scorers.** Prompt alignment (CLIPScore), a vision-language-model
  judge, and cheap regression signals for harvested entries (dimension parity,
  perceptual distance to the reference output). Today the report is for human
  eyes only.
- **Cost and timing columns.** Split wait, generation and download time per
  cell, attach a cost estimate per provider, and flag outliers in the report.
- **Workflow version in the cache.** The dispatcher returns the deployed
  workflow's hash with each job. Recording it per cell and warning when a
  cached cell's hash differs would catch stale cache hits after a redeploy.
- **Running sweeps on the cluster.** Execute a sweep as an Argo Workflow next
  to the platform, with cells fanned out as steps and results in S3 and
  MLflow.
