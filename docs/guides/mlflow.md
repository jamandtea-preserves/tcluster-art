# MLflow Integration

This guide covers how the platform uses MLflow as the durable record for LoRA training: what data gets logged, how it gets there, how to look at a run, and how to troubleshoot.

MLflow is distinct from the dispatcher's observability pipeline (see [observability.md](observability.md) for metrics, traces and logs). The dispatcher serves production inference and its telemetry goes to Prometheus, an OTLP collector and your log store. MLflow is specifically for *training*: every LoRA training job produces a run with hyperparameters, metric curves, system metrics, input datasets, and the trained model artifact. Argo workflows are garbage-collected after their retention period; **MLflow is where the long-term training record lives.**

MLflow is optional. Without it, training still runs and LoRAs still land on the shared model volume, but `training_metrics`, the run links and the LoRA list (`list_loras`, `GET /api/loras`) are unavailable. See [deploying.md](../deploying.md).

## Overview

| Component | Location | Version |
|---|---|---|
| Tracking server (in-cluster) | e.g. `http://mlflow.mlflow.svc:5000` | MLflow 3.x server (e.g. `ghcr.io/mlflow/mlflow:v3.10.1-full`) |
| Tracking server (browser) | e.g. `http://mlflow.your-tailnet.ts.net/` (private network) | same |
| Trainer client | `mlflow-skinny` in the trainer image | see `containers/trainer/requirements.txt` |
| Platform-service Go client | `platform-service/internal/mlflow/client.go` | narrow HTTP wrapper around runs, metric history and registered models |
| Experiment name | `lora/{lora_name}` by default, or the `mlflow_experiment` you pass | set via `MLFLOW_EXPERIMENT_NAME` on the trainer |

### What a training run looks like in MLflow

```
MLflow Run
│
├─ Info
│   ├─ run_id (UUID)
│   ├─ run_name (mlflow-generated, e.g. "loud-elk-882")
│   ├─ status: RUNNING | FINISHED | FAILED
│   └─ start_time / end_time
│
├─ Params           ← mlflow.log_params(...) on rank 0
│   ├─ base_model                (e.g. "Qwen/Qwen-Image-2512")
│   ├─ trigger_word               (e.g. "mystyle")
│   ├─ output_name                (LoRA name)
│   ├─ dataset_s3_uri
│   ├─ steps / learning_rate / lora_rank / resolution
│   ├─ image_count
│   ├─ num_gpus
│   └─ resumed_from
│
├─ Tags             ← mlflow.set_tag(...) on rank 0
│   ├─ argo_workflow_name
│   ├─ argo_workflow_namespace
│   ├─ dataset_id                 (the platform-service dataset UUID)
│   ├─ base_model
│   └─ ddp_world_size             (only set when num_gpus > 1)
│
├─ Metrics          ← mlflow.log_metric(...) per training step (rank 0)
│   ├─ loss                       (from the training loop, forwarded inline)
│   ├─ lr                         (from lr_scheduler.get_last_lr())
│   └─ system/*                   (GPU, CPU, disk, memory, network)
│
├─ Inputs           ← mlflow.log_input(MetaDataset, context="training")
│   └─ dataset
│       ├─ name: <dataset_id>
│       ├─ digest: <sha256[:8]>
│       ├─ source_type: "s3"
│       ├─ source: {"uri": "s3://.../datasets/<id>"}
│       └─ tags: image_count, trigger_word, mlflow.data.context
│
├─ Artifacts        ← mlflow.log_artifact(...)
│   ├─ lora/<name>.safetensors
│   └─ samples/*.png              (up to 5 sample images)
│
└─ LoggedModel (external)  ← mlflow.create_external_model(...)
    ├─ model_id: m-<uuid>
    ├─ source_run_id: (this run)
    └─ tags: base_model, trigger_word, training_type,
             dataset_id, efs_path, file_size_mb
```

Plus a separate **Registered Model** in the MLflow model registry (`mlflow.register_model(...)`), keyed by the LoRA name, with auto-incrementing versions on retrains.

### Signal flow

```
Argo Workflow: lora-training-*
│
├─ caption (auto-caption, JoyCaption)          ← not logged to MLflow
│
├─ train-lora (python3 run_training.py)        ← rank 0 writes everything
│  │
│  orchestrator.py:
│  ├─ MLflowRun context manager (mlflow_run.py):
│  │   ├─ mlflow.set_tracking_uri(MLFLOW_TRACKING_URI)
│  │   ├─ mlflow.set_experiment(MLFLOW_EXPERIMENT_NAME)
│  │   ├─ mlflow.enable_system_metrics_logging()   ← pynvml + psutil
│  │   ├─ mlflow.start_run()
│  │   ├─ mlflow.log_params({...})
│  │   ├─ mlflow.set_tag({...})
│  │   └─ mlflow.log_input(MetaDataset, context="training")
│  ├─ trainer.loop.train(inputs, adapter)
│  │  │
│  │  per optimizer step, gated to is_main_process:
│  │  └─ _log_metrics_to_mlflow: log_metric("loss", ...), log_metric("lr", ...)
│  │
│  MLflowRun.finalize() on success:
│  ├─ mlflow.log_artifact(final_safetensors, "lora")
│  ├─ mlflow.log_artifact(sample_image, "samples")
│  └─ (context manager exit) mlflow.end_run()
│
│  Outputs (written to /tmp, captured as Argo output parameters):
│  ├─ /tmp/mlflow_run_id.txt    → train-lora.outputs.mlflow-run-id
│  └─ /tmp/mlflow_run_url.txt   → train-lora.outputs.mlflow-run-url
│
└─ register-lora (python3 register.py)
   │
   ├─ Download .safetensors from S3 → /models/loras/ on the shared model volume
   ├─ Upload the S3 JSON registry record
   │   └─ includes mlflow_run_id threaded from the train-lora step via
   │      --mlflow-run-id={{inputs.parameters.mlflow-run-id}}
   └─ mlflow.create_external_model(...) + mlflow.register_model(...)
       (best-effort; failure does NOT fail the Argo step)
```

## Per-step metric forwarding

The trainer emits `loss` and `lr` to MLflow once per optimizer step, gated to `accelerator.is_main_process` so multi-GPU runs don't write duplicates. The call is `_log_metrics_to_mlflow` in `containers/trainer/trainer/loop.py`, right after the optimizer step.

`mlflow.active_run()` returns the run started by `mlflow_run.py::MLflowRun` in the orchestrator before `train()` was called; the training loop runs in-process, so the active-run state carries through.

**Why inline instead of accelerate's `report_to="mlflow"` tracker.** Accelerate ships an MLflow tracker that manages `start_run`/`end_run` internally. That collides with `MLflowRun`'s lifecycle (Argo output params, `log_input(MetaDataset)`, the final artifact log, and preserving FAILED/FINISHED status across the training exception path). A few inline lines are a simpler contract than wiring around accelerate's tracker.

**Error handling.** The forwarding call swallows exceptions on purpose. An MLflow outage during training (server restart, network blip) must not kill a 40-minute run. If metric forwarding is silently failing and you need to diagnose, temporarily make the `except` log the traceback and submit a test run.

### Metric keys

| Key | Source | Cadence |
|---|---|---|
| `loss` | Per-step inline `mlflow.log_metric` call in the training loop | per training step |
| `lr` | Same source; value from `lr_scheduler.get_last_lr()[0]` | per training step |
| `system/gpu_*` | `mlflow.enable_system_metrics_logging()` (pynvml) | wall-clock sampled (~10s) |
| `system/cpu_utilization_percentage` | same (psutil) | wall-clock sampled |
| `system/system_memory_usage_megabytes` | same (psutil) | wall-clock sampled |
| `system/disk_*` | same (psutil) | wall-clock sampled |
| `system/network_*` | same (psutil) | wall-clock sampled |

System metrics are enabled only on rank 0; multiple ranks logging to the same run would produce duplicate samples.

The platform service's `training_metrics` summary pulls full histories for `loss` and `lr` (`historySeriesKeys` in `platform-service/internal/service/training.go`) and reports the latest value of every other metric.

**GPU metrics need `pynvml`.** `mlflow-skinny` does not pull it in, and MLflow's GPU monitor silently skips GPU metrics (logging `"Skip logging GPU metrics"` at INFO) if it's missing. The trainer image installs `nvidia-ml-py` (which provides the `pynvml` module) via `containers/trainer/requirements.txt`, and the Containerfile's build-time smoke test checks `import pynvml`.

## Dataset breadcrumb: MetaDataset + log_input

Image-folder datasets don't fit MLflow's first-class `Dataset` abstractions (`from_pandas`, `from_numpy`, `from_huggingface`, etc.), which are tabular. The trainer uses `MetaDataset` instead: a metadata-only reference that stores the source URI, name, and digest, not the bytes.

```python
from mlflow.data.dataset_source_registry import resolve_dataset_source
from mlflow.data.meta_dataset import MetaDataset

ds_source = resolve_dataset_source(dataset_s3_uri)
# → S3ArtifactDatasetSource (auto-registered at mlflow import time)

ds = MetaDataset(source=ds_source, name=dataset_id)
mlflow.log_input(
    ds,
    context="training",
    tags={
        "image_count": str(image_count),
        "trigger_word": trigger_word,
    },
)
```

In the UI this populates the run's **Datasets** tab with a clickable S3 URI, the sha256 digest (computed over name + source + schema), and the custom tags.

The call is wrapped in `try: ... except Exception`, so optional-dependency drift in mlflow-skinny (MetaDataset is gated behind `with suppress(ImportError):` in `mlflow/data/__init__.py`) can't break the training run. The fallback is the `dataset_s3_uri` param, which still links the run to the dataset.

**Dependency note.** `MetaDataset` transitively imports `mlflow.types.Schema`, which imports `numpy`. Numpy comes in with torch/transformers in the trainer image. If you ever strip those out, MetaDataset will silently stop working via the `suppress(ImportError)` gate and datasets will stop appearing on runs. Training still succeeds.

## Model registry

The platform writes two records per trained LoRA:

| Registry | Location | Role |
|---|---|---|
| MLflow model registry | Registered model named after the LoRA | **What the platform reads.** `GET /api/loras`, `GET /api/loras/{id}`, `list_loras` and the UI's LoRA list come from here. Training the same LoRA name twice produces v1, v2, v3 automatically, each linked to its source run. Written best-effort by `register.py`; failure is logged at WARNING and does NOT fail the Argo step. |
| S3 JSON | `s3://.../registry/<uuid>.json`, one file per registration | A plain metadata record with fields MLflow doesn't hold well: `file_size_mb`, `sample_images`, `training_params`, `lora_hash`. Always written; useful for tooling that doesn't talk to MLflow. |

### Why `create_external_model` instead of `log_model`

MLflow's standard model-logging flows (`mlflow.pyfunc.log_model`, `mlflow.sklearn.log_model`, etc.) require an `MLmodel` file describing flavor, signature, and Python environment. A raw `.safetensors` LoRA has none of that: ComfyUI loads it at inference time, outside any MLflow flavor.

`mlflow.create_external_model()` (MLflow 3.x) is designed for this case. It creates a `LoggedModel` entity tagged `mlflow.model.isExternal=true` with no flavor requirement, no signature, and no artifacts uploaded to MLflow's artifact store. The `.safetensors` stays in S3 and on the shared volume; the LoggedModel is pure metadata.

```python
logged_model = mlflow.create_external_model(
    name=lora_name,
    source_run_id=mlflow_run_id,  # threaded from the train-lora step's output
    tags={
        "base_model": base_model,
        "trigger_word": trigger_word,
        "training_type": training_type,
        "dataset_id": dataset_id,
        "efs_path": f"loras/{lora_name}.safetensors",
        "file_size_mb": f"{file_size_mb:.1f}",
    },
)

mv = mlflow.register_model(
    model_uri=f"models:/{logged_model.model_id}",
    name=lora_name,
    tags={
        "base_model": base_model,
        "trigger_word": trigger_word,
        "training_type": training_type,
    },
)
```

The `models:/<model_id>` URI form is the MLflow 3.x way to create a registered model version from a LoggedModel (see the `register_model` docstring in `mlflow/tracking/_model_registry/fluent.py`). This is what makes "register an external model" work without pyfunc. (`efs_path` is a historical tag name; it is the path relative to the shared model volume.)

Registry version tags are a deliberate subset of LoggedModel tags: the LoggedModel holds everything (`efs_path`, `file_size_mb`, etc.); the registered model version carries only the three identifying fields (`base_model`, `trigger_word`, `training_type`) used for search and filtering.

**What won't work for an external LoRA model:**
- The MLflow UI "Register Model" button (expects an MLmodel dir)
- `mlflow models serve ...` (expects a pyfunc wrapper)
- Model lineage features that assume a deployable artifact

The registry is used purely as a named, versioned tag store with run lineage.

## Argo parameter threading

`register.py` needs the MLflow run ID from the `train-lora` step to link the LoggedModel and registered version. train-lora writes `/tmp/mlflow_run_id.txt` right after `mlflow.start_run()` and declares it as an Argo output parameter; register-lora receives it via `inputs.parameters.mlflow-run-id` and passes it as a CLI arg.

```yaml
# In the train entrypoint's steps block
- - name: register
    template: register-lora
    arguments:
      parameters:
        - name: mlflow-run-id
          value: "{{steps.train-lora.outputs.parameters.mlflow-run-id}}"

# In the register-lora template
- name: register-lora
  inputs:
    parameters:
      - name: mlflow-run-id
        default: ""
  container:
    args:
      - "--mlflow-run-id={{inputs.parameters.mlflow-run-id}}"
    env:
      - name: MLFLOW_TRACKING_URI
        value: "http://mlflow.mlflow.svc:5000"
```

`MLFLOW_TRACKING_URI` has to be set on the register-lora container too; it isn't inherited from train-lora. **This is a duplication hazard.** If MLflow moves, both the train-lora *and* register-lora containers need updating in each of the four `workflow-template*.yaml` variants (1/2/4/8 GPU), or in one overlay patch that covers them.

`register_in_mlflow()` early-exits silently if `mlflow-run-id` is empty (e.g. MLflow was unavailable during training) or `MLFLOW_TRACKING_URI` is unset. The S3 JSON record is written in both cases.

## UI → MLflow link

Every training job in the platform UI's LoRA Training tab has a **MLflow: View live metrics →** link in its inline detail (rendered by `openTrainingJob` in `platform-service/ui/src/main.js`). Clicking opens the MLflow run page in a new tab.

The link is wired through these hops:

1. `run_training.py` writes `/tmp/mlflow_run_url.txt`, using `MLFLOW_UI_URL` (the browser-facing MLflow URL, set as an env var on the train-lora container) as the base
2. Argo captures the file as an output parameter on the `train-lora` step
3. `platform-service/internal/argo/client.go` pulls node outputs when fetching training-job status
4. `GET /api/training/jobs/{id}` surfaces `mlflow_run_url` in the JSON response
5. The UI renders it as a link when the field is non-empty

The URL is captured on both success AND failure: the `/tmp/mlflow_run_*.txt` files are written immediately after `mlflow.start_run()`, so a run that later fails is still linked from the UI.

The platform service also takes `MLFLOW_UI_URL` to build links for registered LoRAs.

## Querying training metrics from the platform service

The platform service wraps MLflow so agents and the UI can read metrics without talking to MLflow directly:

| Endpoint / Tool | Backing code | Purpose |
|---|---|---|
| `GET /api/training/jobs/{id}` | `service.TrainingService.Get` | Status + MLflow `run_id` / `run_url` + Argo step phases |
| `GET /api/training/jobs/{id}/metrics`, MCP `training_metrics` | `service.TrainingService.GetMetrics` | Structured loss / learning-rate summary + latest system metrics |
| MCP `training_logs` | `service.TrainingService.TailTrainingLogs` | Tail of the train-lora pod's stdout |
| MCP `training_status` / `list_training_jobs` | `service.TrainingService.Get` / `List` | Same as REST, text-formatted for agents |

`GetMetrics` pulls the full step-by-step history of the summary series via the Go client at `platform-service/internal/mlflow/client.go` and computes summary stats (EMA α=0.1, rolling-50 average, first-half vs last-half mean, latest value, recent-30-point tail). Everything else on the run, including `system/*` samples, is reported as a single latest value rather than a full series, to keep the response compact for an LLM agent.

## Looking at a run in the MLflow UI

The MLflow 3.x run page has four tabs. Metric rendering is filtered by key prefix.

| Tab | What's there | Filter |
|---|---|---|
| **Model metrics** | Training metrics (`loss`, `lr`) | Metric keys NOT starting with `system/` |
| **System metrics** | Hardware telemetry (`system/gpu_*`, `system/cpu_*`, etc.) | Metric keys starting with `system/` |
| **Datasets** | Input datasets from `log_input()` | `run.inputs.dataset_inputs` |
| **Artifacts** | Files from `log_artifact()` (LoRA `.safetensors`, sample images) | Run's artifact store |

The Overview tab's "Metrics" table also segments by prefix: system metrics under a "System metrics" sub-header, training metrics under "Model metrics".

### Browser staleness gotcha

**The run page fetches `latestMetrics` once on mount and never auto-refreshes.** If you open the run page *during* the trainer's model-loading warmup, before the training loop has emitted its first `loss` metric, the UI caches "this run has only `system/*` metrics" and keeps showing an empty Model metrics tab even after training starts producing loss data.

**Fix:** hard-refresh the browser (Ctrl-F5 / Cmd-Shift-R), or close and reopen the run tab. The metrics are on the server; only the UI is stale.

This is easy to hit on long warmups: the 4-GPU Qwen-Image path can take ~15 minutes of model loading and baseline sampling before step 1.

## Configuration Reference

### Trainer container env vars (set in `gitops/platform/training/workflow-template*.yaml`)

| Env Var | Used in | Notes |
|---|---|---|
| `MLFLOW_TRACKING_URI` | train-lora + register-lora | In-cluster tracking URL, duplicated across both containers. Tracking is skipped if unset |
| `MLFLOW_EXPERIMENT_NAME` | train-lora | From the workflow's `mlflow-experiment` parameter |
| `MLFLOW_UI_URL` | train-lora | Browser-facing base URL used to build the `mlflow_run_url.txt` output |
| `ARGO_WORKFLOW_NAME` | train-lora | `{{workflow.name}}`, tagged on the MLflow run for cross-linking |
| `ARGO_WORKFLOW_NAMESPACE` | train-lora | `{{workflow.namespace}}` |
| `NUM_GPUS` | train-lora | Controls multi-GPU re-exec under `accelerate launch` |

### Platform-service env vars

| Env Var | Default | Description |
|---|---|---|
| `MLFLOW_TRACKING_URI` | (none) | Enables `TrainingService.GetMetrics`, the `training_metrics` MCP tool and the LoRA list. If unset, those return an "MLflow client not configured" error; `training_status` / `list_training_jobs` still work. |
| `MLFLOW_UI_URL` | (none) | Browser-facing MLflow URL used for links in API responses and the UI. |

Where to set these for your deployment: [deploying.md](../deploying.md).

## Verification

Replace the URLs with your own.

### Check MLflow is reachable from inside the cluster

```bash
kubectl -n mlflow run mlflow-ping-$RANDOM --rm -it --restart=Never \
  --image=curlimages/curl:latest --command -- \
  curl -s http://mlflow.mlflow.svc:5000/version
# → "3.10.1"
```

### Check a recent training run has all the expected fields

```bash
RUN_ID=<run_id>
kubectl -n mlflow run mlflow-query-$RANDOM --rm -i --restart=Never \
  --image=curlimages/curl:latest --command -- \
  curl -s "http://mlflow.mlflow.svc:5000/ajax-api/2.0/mlflow/runs/get?run_id=$RUN_ID"
```

Expect:
- `data.metrics[].key == "loss"` and `"lr"`: metric forwarding working
- `data.metrics[].key` matching `^system/gpu_`: pynvml working
- `inputs.dataset_inputs[].dataset.source_type == "s3"`: MetaDataset constructed correctly
- `data.tags[].key == "mlflow.data.context"`: dataset input logged
- `data.params[].key == "dataset_s3_uri"`: fallback breadcrumb populated

### Check a LoRA is registered in the model registry

```bash
LORA_NAME=<lora-name>
kubectl -n mlflow run mlflow-query-$RANDOM --rm -i --restart=Never \
  --image=curlimages/curl:latest --command -- \
  curl -s "http://mlflow.mlflow.svc:5000/ajax-api/2.0/mlflow/registered-models/get?name=$LORA_NAME"
```

Expect:
- `registered_model.latest_versions[0].source` starts with `models:/m-`: registered from a LoggedModel
- `registered_model.latest_versions[0].run_id == <training run id>`: run lineage linked
- `registered_model.latest_versions[0].tags` has `base_model`, `trigger_word`, `training_type`

### Check the UI → MLflow link

```bash
curl -s http://platform.example.com/api/training/jobs/<workflow-name> \
  | jq '.mlflow_run_url'
# → "http://mlflow.your-tailnet.ts.net/#/experiments/<experiment_id>/runs/<run_id>"
```

### Check the S3 JSON record includes `mlflow_run_id`

```bash
aws s3 cp s3://your-bucket-datasets/registry/<uuid>.json - | jq '.mlflow_run_id'
# → "<run_id>"  (must not be empty)
```

## Troubleshooting

### Model metrics tab is empty, System metrics tab has data

Almost always browser staleness (see "Browser staleness gotcha" above): hard-refresh. If a hard refresh doesn't help, metric forwarding is silently failing: the `except` in `trainer/loop.py::_log_metrics_to_mlflow` is eating the real error. Temporarily make it log the traceback, rebuild the image, and submit a test run. The first-step traceback will tell you whether `mlflow.active_run()` returned `None` (the orchestrator didn't start a run), MLflow is unreachable, or something else.

Also check `kubectl logs <train-lora-pod> -c main | grep "MLflow run started"`. If that line is missing, the orchestrator's `MLflowRun` context manager never entered, which means `mlflow.start_run()` raised during `MLflowRun.__enter__`. The traceback above that gap has the cause.

### `system/gpu_*` metrics missing but `system/cpu_*` present

`pynvml` isn't installed or isn't importable. Check:
```bash
kubectl -n comfyui exec <train-lora-pod> -c main -- python3 -c "import pynvml; pynvml.nvmlInit(); print(pynvml.nvmlDeviceGetCount())"
```
If `import pynvml` fails, `containers/trainer/requirements.txt` or the Containerfile's install layer is broken. If `nvmlInit()` fails, it's a CUDA driver / NVIDIA device plugin problem, not a Python problem.

### `No MLflow run ID provided; skipping MLflow model registration` in register-lora logs

Either train-lora didn't write `/tmp/mlflow_run_id.txt`, or the output parameter didn't thread through to register-lora.

- Check the train-lora pod log for `MLflow run started: id=<...>`. If missing, `mlflow.start_run()` failed inside `MLflowRun.__enter__` (tracking URI unreachable, auth) and no run was created; the traceback in the log has the cause.
- Check the deployed workflow template: both `outputs.parameters.mlflow-run-id` on the train-lora template AND `arguments.parameters.mlflow-run-id` on the register step must be present.
  ```bash
  kubectl -n comfyui get workflowtemplate lora-training -o yaml | grep -A5 "mlflow-run-id"
  ```
- Check the register-lora container has `MLFLOW_TRACKING_URI` set.

### Dataset breadcrumb missing from the run

The trainer log should show `Logged dataset input to MLflow: <dataset_id>` right after `MLflow run started:`. If it's missing, `log_input` raised and was caught. Grep for `Failed to log dataset input to MLflow`; that WARNING carries the full traceback. Likely causes:
- `MetaDataset` not importable (numpy missing behind mlflow-skinny's `suppress(ImportError)` gate; unlikely given the trainer imports torch)
- The S3 URI didn't resolve via `resolve_dataset_source`

### S3 JSON records with empty `mlflow_run_id`

The Argo parameter threading isn't working. Same checks as above: the deployed WorkflowTemplate must have both `outputs.parameters.mlflow-run-id` and `arguments.parameters.mlflow-run-id`. All four variants (1/2/4/8 GPU) need the same threading.

### `Skip logging GPU metrics` in trainer logs but pynvml is installed

pynvml imported but MLflow's GPU monitor still failed: likely a CUDA driver / library mismatch, or the pod has no GPU attached (missing `nvidia.com/gpu` request, missing device plugin on the node). Check node labels:
```bash
kubectl get node <node-name> -o jsonpath='{.metadata.labels.nvidia\.com/gpu\.product}'
```

### MLflow UI 404 on `/ajax-api/3.0/mlflow/logged-models/<id>`

`/ajax-api/3.0/...` isn't a valid path for all LoggedModel endpoints in 3.10. Use the `registered-models/get` + `model-versions/get` paths instead; the registered model version's `source: models:/<model_id>` proves the LoggedModel exists. For direct LoggedModel introspection, check `mlflow/tracking/_logged_model/` in the MLflow source for the current REST path.

## Key Files

| File | Purpose |
|---|---|
| `containers/trainer/run_training.py` | Thin CLI entrypoint: argparse, then `orchestrator.main` |
| `containers/trainer/orchestrator.py` | End-to-end flow: dataset download, MLflow run lifecycle via `MLflowRun`, `trainer.loop.train`, checkpoint upload |
| `containers/trainer/mlflow_run.py` | `MLflowRun` context manager: `start_run` / `log_params` / `set_tag` / `log_input` / artifact upload / `end_run` in one rank-0-gated scope |
| `containers/trainer/distributed.py` | `maybe_self_exec()`: re-execs under `accelerate launch --num_processes=N` when `NUM_GPUS > 1` |
| `containers/trainer/trainer/loop.py` | The training loop; `_log_metrics_to_mlflow` forwards `loss` and `lr` per step |
| `containers/trainer/register.py` | `register_in_mlflow()`: `create_external_model` + `register_model` |
| `containers/trainer/requirements.txt` | `mlflow-skinny`, `nvidia-ml-py` (pynvml), `psutil` |
| `containers/trainer/Containerfile` | Installs the above + the `import pynvml` smoke test |
| `gitops/platform/training/workflow-template.yaml` (+ 2gpu/4gpu/8gpu variants) | `MLFLOW_TRACKING_URI` / `MLFLOW_UI_URL` / `MLFLOW_EXPERIMENT_NAME` env on train-lora and register-lora; `mlflow-run-id` parameter threading |
| `platform-service/internal/mlflow/client.go` | Go HTTP client for runs, metric history and registered models |
| `platform-service/internal/service/training.go` | `TrainingService.Get` pulls the MLflow run ID/URL from Argo node outputs; `GetMetrics` summarizes metric history |
| `platform-service/internal/service/lora.go` | LoRA list and detail from the MLflow model registry |
| `platform-service/internal/argo/client.go` | Argo workflow status fetch, including per-step output parameters `mlflow-run-id` / `mlflow-run-url` |
| `platform-service/internal/mcp/tools.go` | `training_metrics`, `training_logs`, `training_status`, `list_training_jobs`, `list_loras` MCP tools |
| `platform-service/internal/handlers/api.go` | `GET /api/training/jobs/{id}` surfaces `mlflow_run_id` and `mlflow_run_url` |
| `platform-service/ui/src/main.js` | `openTrainingJob` renders the "View live metrics →" link |

## Related Guides

- [Getting Started](getting-started.md): platform overview, MCP tools, LoRA training end-to-end
- [LoRA Training](lora-training.md): presets, GPU counts, the trainer's architecture
- [Observability](observability.md): telemetry for the *dispatcher* (distinct from MLflow, which covers training)
- [Dispatcher Guide](dispatcher.md): production inference gateway
