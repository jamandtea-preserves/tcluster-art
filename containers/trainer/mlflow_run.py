# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""MLflow run lifecycle as a rank-0-gated context manager.

Consolidates every MLflow interaction a training job makes into one
class: start_run/end_run, parameter logging, run tagging, dataset input
logging, live-metric forwarding (driven by the training loop's direct
``mlflow.log_metric`` calls), sample-image and final-safetensors artifact
uploads, and Argo output parameter files.

On non-rank-0 processes the entire class is a no-op. The orchestrator
hands the same instance to every rank; only rank 0 does work.

MLflow is a secondary concern: every method that touches it is wrapped
so that an MLflow outage cannot fail the training job. S3 uploads in
``finalize`` are load-bearing and are NOT wrapped — if S3 is broken the
training job must fail so we don't silently lose the trained LoRA.
"""

from __future__ import annotations

import logging
from pathlib import Path
from types import TracebackType

from config import TrainingConfig
from dataset_io import find_final_safetensors, find_sample_images

logger = logging.getLogger(__name__)


class MLflowRun:
    """Rank-0-gated MLflow run lifecycle.

    Usage::

        with MLflowRun(config, ...) as run:
            try:
                train(inputs, adapter)
            except BaseException:
                run.mark_failed()
                raise
            run.finalize(config.output_dir, config.output_name)
    """

    def __init__(
        self,
        config: TrainingConfig,
        backend_name: str,
        world_size: int,
        image_count: int,
        dataset_id: str,
        resumed_from: str,
        is_main: bool,
        s3_client,
        bucket: str,
    ) -> None:
        self._config = config
        self._backend_name = backend_name
        self._world_size = world_size
        self._image_count = image_count
        self._dataset_id = dataset_id
        self._resumed_from = resumed_from
        self._is_main = is_main
        self._s3_client = s3_client
        self._bucket = bucket
        self._skip = not is_main or not config.mlflow_tracking_uri
        self._run_active = False
        self._exit_status: str | None = None
        self._mlflow = None  # imported lazily in __enter__

    def __enter__(self) -> MLflowRun:
        if self._skip:
            return self

        try:
            import mlflow

            self._mlflow = mlflow
            mlflow.set_tracking_uri(self._config.mlflow_tracking_uri)
            # Experiment grouping: if MLFLOW_EXPERIMENT_NAME is set to
            # something other than the default "lora-training", use it
            # as-is — this lets exploration sweeps group many runs into
            # one experiment for side-by-side comparison in MLflow's UI.
            # Otherwise, fall back to per-LoRA experiments (one experiment
            # per output_name) which is the right default for production
            # where each LoRA is a distinct product.
            if self._config.mlflow_experiment_name != "lora-training":
                experiment_name = self._config.mlflow_experiment_name
            else:
                experiment_name = f"lora/{self._config.output_name}"
            mlflow.set_experiment(experiment_name)

            # System metrics tab: GPU/CPU/RAM sampled by pynvml + psutil.
            # Best-effort; older mlflow-skinny builds may not expose this.
            try:
                mlflow.enable_system_metrics_logging()
                logger.info("MLflow system metrics logging enabled (GPU/CPU/RAM)")
            except Exception:
                logger.warning("MLflow system metrics logging unavailable", exc_info=True)

            mlflow.start_run()
            self._run_active = True

            mlflow.log_params(
                {
                    "base_model": self._config.base_model,
                    "trigger_word": self._config.trigger_word,
                    "output_name": self._config.output_name,
                    "dataset_s3_uri": self._config.dataset_s3_uri,
                    "steps": self._config.steps,
                    "learning_rate": self._config.lr,
                    "lora_rank": self._config.lora_rank,
                    "lora_alpha": self._config.lora_rank,  # alpha=rank, scaling=1.0
                    "lora_scaling": 1.0,
                    "resolution": self._config.resolution,
                    "image_count": self._image_count,
                    "resumed_from": self._resumed_from,
                    "num_gpus": self._config.num_gpus,
                    "backend": self._backend_name,
                }
            )

            if self._config.argo_workflow_name:
                mlflow.set_tag("argo_workflow_name", self._config.argo_workflow_name)
            if self._config.argo_workflow_namespace:
                mlflow.set_tag("argo_workflow_namespace", self._config.argo_workflow_namespace)
            if self._dataset_id:
                mlflow.set_tag("dataset_id", self._dataset_id)
            mlflow.set_tag("base_model", self._config.base_model)
            mlflow.set_tag("backend", self._backend_name)
            if self._world_size > 1:
                mlflow.set_tag("ddp_world_size", str(self._world_size))

            self._log_dataset_input()
            self._write_argo_output_params()

            logger.info("MLflow run started: id=%s", mlflow.active_run().info.run_id)
        except Exception:
            # If MLflow setup fails we continue training without tracking —
            # never fail the job because the observability layer is down.
            logger.warning(
                "MLflow setup failed; training will proceed without tracking",
                exc_info=True,
            )
            self._run_active = False
            self._mlflow = None

        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        if not self._run_active or self._mlflow is None:
            return

        status = "FAILED" if exc_type is not None else (self._exit_status or "FINISHED")
        try:
            self._mlflow.end_run(status=status)
        except Exception:
            logger.warning("MLflow end_run(%s) failed", status, exc_info=True)
        self._run_active = False

    def mark_failed(self) -> None:
        """Record a failed training run in MLflow.

        Called by the orchestrator from the training exception handler
        BEFORE re-raising. Sets a status param and marks the run FAILED so
        end_run in __exit__ doesn't override the status.
        """
        if not self._run_active or self._mlflow is None:
            return
        try:
            self._mlflow.log_param("status", "failed")
        except Exception:
            logger.warning("MLflow log_param(status=failed) failed", exc_info=True)
        self._exit_status = "FAILED"

    def finalize(self, output_dir: Path, output_name: str, output_s3_prefix: str) -> None:
        """Upload final safetensors + sample images and log them as MLflow artifacts.

        Runs on rank 0 after training succeeds. S3 uploads are load-bearing
        (a failure here fails the job); MLflow artifact calls are best-effort.
        """
        if not self._is_main:
            return

        final_s3_prefix = f"{output_s3_prefix}/final"

        final_safetensors = find_final_safetensors(output_dir)
        if final_safetensors is None:
            logger.error("No .safetensors file found in output directory %s", output_dir)
            self.mark_failed()
            raise RuntimeError(f"Training produced no safetensors file in {output_dir}")

        final_s3_key = f"{final_s3_prefix}/{output_name}.safetensors"
        logger.info(
            "Uploading final LoRA: %s -> s3://%s/%s",
            final_safetensors, self._bucket, final_s3_key,
        )
        self._s3_client.upload_file(str(final_safetensors), self._bucket, final_s3_key)

        sample_images = find_sample_images(output_dir)
        for sample_path in sample_images:
            s3_key = f"{output_s3_prefix}/samples/{sample_path.name}"
            logger.info(
                "Uploading sample image: %s -> s3://%s/%s",
                sample_path, self._bucket, s3_key,
            )
            self._s3_client.upload_file(str(sample_path), self._bucket, s3_key)
        logger.info("Uploaded %d sample images", len(sample_images))

        # MLflow artifact logging is best-effort from here on.
        if self._run_active and self._mlflow is not None:
            try:
                self._mlflow.log_artifact(str(final_safetensors), "lora")
                for sample_path in sample_images[:5]:
                    self._mlflow.log_artifact(str(sample_path), "samples")
                self._mlflow.log_params(
                    {
                        "status": "completed",
                        "final_s3_uri": f"s3://{self._bucket}/{final_s3_prefix}/{output_name}.safetensors",
                        "sample_count": len(sample_images),
                    }
                )
            except Exception:
                logger.warning(
                    "Failed to log artifacts to MLflow — S3 upload unaffected",
                    exc_info=True,
                )

        self._exit_status = "FINISHED"
        logger.info(
            "Training complete. Final LoRA: s3://%s/%s/%s.safetensors",
            self._bucket, final_s3_prefix, output_name,
        )

    # ---------- internals ----------

    def _log_dataset_input(self) -> None:
        """Link the dataset S3 URI to the MLflow run via MetaDataset.

        Lets the run view's Datasets tab surface a clickable breadcrumb
        back to S3, and makes the run queryable by dataset in the MLflow
        UI. Best-effort: wrapped so optional-dep drift in mlflow-skinny
        doesn't break training.
        """
        if self._mlflow is None:
            return
        try:
            from mlflow.data.dataset_source_registry import resolve_dataset_source
            from mlflow.data.meta_dataset import MetaDataset

            ds_source = resolve_dataset_source(self._config.dataset_s3_uri)
            ds = MetaDataset(
                source=ds_source,
                name=self._dataset_id or self._config.dataset_s3_uri,
            )
            self._mlflow.log_input(
                ds,
                context="training",
                tags={
                    "image_count": str(self._image_count),
                    "trigger_word": self._config.trigger_word,
                },
            )
            logger.info("Logged dataset input to MLflow: %s", self._dataset_id)
        except Exception:
            logger.warning(
                "Failed to log dataset input to MLflow; run still linked via "
                "dataset_s3_uri param",
                exc_info=True,
            )

    def _write_argo_output_params(self) -> None:
        """Write /tmp/mlflow_run_id.txt and /tmp/mlflow_run_url.txt.

        Argo's wait sidecar picks these up as output parameters of the
        train-lora step, feeding the platform-service dashboard a live
        link to the MLflow run.
        """
        if self._mlflow is None:
            return
        active_run = self._mlflow.active_run()
        if active_run is None:
            return
        run_id = active_run.info.run_id
        experiment_id = active_run.info.experiment_id
        ui_base = (
            self._config.mlflow_ui_url or self._config.mlflow_tracking_uri or ""
        ).rstrip("/")
        run_url = f"{ui_base}/#/experiments/{experiment_id}/runs/{run_id}"
        logger.info("MLflow run URL: %s", run_url)
        try:
            Path("/tmp/mlflow_run_id.txt").write_text(run_id)
            Path("/tmp/mlflow_run_url.txt").write_text(run_url)
        except Exception:
            logger.warning(
                "Failed to write MLflow run metadata for Argo outputs",
                exc_info=True,
            )
