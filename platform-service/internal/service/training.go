// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/argo"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/mlflow"
	s3client "github.com/jamandtea-preserves/tcluster-art/platform-service/internal/s3"
)

// SubmitTrainingRequest contains all parameters for submitting a training job.
type SubmitTrainingRequest struct {
	DatasetID    string          `json:"dataset_id"`
	BaseModel    string          `json:"base_model"`
	Preset       string          `json:"preset"`
	LoRAName     string          `json:"lora_name"`
	TriggerWord  string          `json:"trigger_word"`
	SkipCaption  bool            `json:"skip_caption"`
	CustomParams *TrainingParams `json:"custom_params,omitempty"`
	// NumGPUs selects the DDP world size for the train-lora step. Valid
	// values: 1, 2, 4, 8. Zero (unset) defaults to 1 on the service layer
	// for HTTP back-compat — callers that want the faster default should
	// set it explicitly. The MCP start_training tool defaults to 4 in its
	// own layer (see mcp/tools.go) because agents benefit from the speedup
	// by default; that asymmetry is intentional — do not "fix" it here.
	NumGPUs int `json:"num_gpus,omitempty"`
	// TrainingType overrides the caption mode and registry metadata. Valid
	// values: "character", "style", "object". When empty, the service
	// resolves it from the dataset's type field (stored in S3 metadata),
	// falling back to the preset default. This decouples hyperparameter
	// presets from caption/registry behavior — a custom preset on a style
	// dataset now gets style-mode captioning automatically.
	TrainingType string `json:"training_type,omitempty"`
	// MLflowExperiment groups runs into a single MLflow experiment for
	// side-by-side comparison. When empty (default), each LoRA gets its
	// own experiment (lora/{output_name}). Set to e.g.
	// "lora/mystyle-exploration" during hyperparameter sweeps.
	MLflowExperiment string `json:"mlflow_experiment,omitempty"`
}

// TrainingParams holds the tunable training hyperparameters.
type TrainingParams struct {
	Steps              int    `json:"steps"`
	LearningRate       string `json:"learning_rate"`
	LoRArank           int    `json:"lora_rank"`
	Resolution         int    `json:"resolution"`
	SampleInterval     int    `json:"sample_interval,omitempty"`
	SamplePrompts      string `json:"sample_prompts,omitempty"` // JSON array of prompts
	CheckpointingSteps int    `json:"checkpointing_steps,omitempty"`
}

// TrainingJob represents a training job with full status details.
type TrainingJob struct {
	WorkflowName string         `json:"workflow_name"`
	DatasetID    string         `json:"dataset_id"`
	LoRAName     string         `json:"lora_name"`
	BaseModel    string         `json:"base_model"`
	Preset       string         `json:"preset"`
	NumGPUs      int            `json:"num_gpus,omitempty"`
	Status       string         `json:"status"`
	StartedAt    string         `json:"started_at,omitempty"`
	FinishedAt   string         `json:"finished_at,omitempty"`
	Message      string         `json:"message,omitempty"`
	Steps        []TrainingStep `json:"steps,omitempty"`
	// MLflowRunID and MLflowRunURL are populated from the train-lora step's
	// Argo output parameters once the trainer pod starts the MLflow run.
	// They appear a few seconds into training and remain visible on completed
	// and failed runs alike — the trainer writes them to /tmp immediately
	// after mlflow.start_run() so Argo captures them even on failure.
	MLflowRunID  string `json:"mlflow_run_id,omitempty"`
	MLflowRunURL string `json:"mlflow_run_url,omitempty"`
}

// TrainingStep represents a step within the training workflow.
type TrainingStep struct {
	Name  string `json:"name"`
	Phase string `json:"phase"`
}

// TrainingJobSummary is a brief view of a training job.
type TrainingJobSummary struct {
	WorkflowName string `json:"workflow_name"`
	DatasetID    string `json:"dataset_id"`
	LoRAName     string `json:"lora_name"`
	BaseModel    string `json:"base_model,omitempty"`
	Status       string `json:"status"`
	StartedAt    string `json:"started_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	MLflowRunID  string `json:"mlflow_run_id,omitempty"`
	MLflowRunURL string `json:"mlflow_run_url,omitempty"`
}

// presetToTrainingType maps a preset name to the training-type value that
// register.py and caption.py accept (one of: character, style, object).
//
// Training-type drives the captioning prompt (caption.py) and the registry
// metadata written by register.py. It is ORTHOGONAL to the preset, which
// controls hyperparameters. A single switch cannot conflate them: the "custom"
// preset in particular carries no implicit training-type, so we default to
// "character" — the most common LoRA use case and the same default the
// workflow template uses when training-type is unset.
//
// Keep this function in sync with:
//   - containers/trainer/register.py argparse --training-type choices
//   - containers/trainer/caption.py argparse --mode choices
//   - gitops/platform/training/workflow-template.yaml default
//
// Unknown presets fall through to "character" so the register step never
// fails on a bad preset-name mapping — the preset itself will have already
// been rejected by presetConfig lookup before this function runs on a valid
// submit path.
func presetToTrainingType(preset string) string {
	switch preset {
	case "style", "qwen-style":
		return "style"
	case "object":
		return "object"
	case "character", "character-quick", "character-quality", "qwen-character":
		return "character"
	case "custom":
		// custom preset has no implicit training-type; default to character
		// to match the workflow template default and keep register.py happy.
		return "character"
	default:
		return "character"
	}
}

// PresetInfo describes a training preset for the dashboard UI.
type PresetInfo struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Family      string         `json:"family"` // "flux", "qwen", or "any"
	Params      TrainingParams `json:"params"`
}

// ListPresets returns all available presets with descriptions for the UI.
func (s *TrainingService) ListPresets() []PresetInfo {
	return []PresetInfo{
		{ID: "character-quick", Name: "Character (Quick)", Description: "First draft character LoRA. Fast, for iterating on captions.", Family: "flux", Params: presetConfig["character-quick"]},
		{ID: "character-quality", Name: "Character (Quality)", Description: "Final character LoRA. More steps + higher rank for facial/structural detail.", Family: "flux", Params: presetConfig["character-quality"]},
		{ID: "style", Name: "Style", Description: "FLUX style LoRA. Teach the model to associate the trigger with a visual style.", Family: "flux", Params: presetConfig["style"]},
		{ID: "object", Name: "Object", Description: "FLUX object LoRA. Props, vehicles, inanimate subjects.", Family: "flux", Params: presetConfig["object"]},
		{ID: "qwen-style", Name: "Qwen Style", Description: "Qwen-Image style LoRA. Bumped step count for Qwen's slower convergence.", Family: "qwen", Params: presetConfig["qwen-style"]},
		{ID: "qwen-character", Name: "Qwen Character", Description: "Qwen-Image character LoRA. Higher rank, lower LR.", Family: "qwen", Params: presetConfig["qwen-character"]},
		{ID: "custom", Name: "Custom", Description: "Bring your own hyperparameters.", Family: "any", Params: TrainingParams{}},
	}
}

// presetConfig maps preset names to concrete training parameters.
var presetConfig = map[string]TrainingParams{
	"character-quick": {
		Steps:          1000,
		LearningRate:   "1e-4",
		LoRArank:       16,
		Resolution:     1024,
		SampleInterval: 250,
	},
	"character-quality": {
		Steps:          2500,
		LearningRate:   "5e-5",
		LoRArank:       32,
		Resolution:     1024,
		SampleInterval: 500,
	},
	"style": {
		Steps:          2000,
		LearningRate:   "1e-4",
		LoRArank:       16,
		Resolution:     1024,
		SampleInterval: 500,
	},
	"object": {
		Steps:          1500,
		LearningRate:   "1e-4",
		LoRArank:       16,
		Resolution:     1024,
		SampleInterval: 500,
	},
	// Qwen-Image presets — training is slower per step due to quantisation
	// overhead; bump step counts accordingly.
	"qwen-style": {
		Steps:          2500,
		LearningRate:   "1e-4",
		LoRArank:       16,
		Resolution:     1024,
		SampleInterval: 500,
	},
	"qwen-character": {
		Steps:          2000,
		LearningRate:   "5e-5",
		LoRArank:       32,
		Resolution:     1024,
		SampleInterval: 500,
	},
}

// gpuResources holds the Kubernetes CPU and memory requests for the
// train-lora step, keyed by DDP world size.
type gpuResources struct {
	CPU    string // e.g. "4", "16" — mapped to resources.requests.cpu
	Memory string // e.g. "32Gi", "128Gi" — mapped to resources.requests.memory
}

// resourcesForGPUs returns the CPU/memory pod requests for a given DDP
// world size. Scales roughly linearly with GPU count but caps memory below
// p4d.24xlarge's ~1113 GiB allocatable so the kubelet, daemonsets, and
// concurrent 1-GPU workloads (dev workspace, fp8 pool) have headroom.
//
// Values are picked based on p4d.24xlarge capacity:
//   - 96 vCPU allocatable ÷ 8 GPU = 12 CPU/GPU on paper; we under-provision
//     slightly to leave room for other tenants on the node.
//   - 1113 GiB memory ÷ 8 GPU = ~139 GiB/GPU on paper; we cap at 240 GiB for
//     the full-node 8-GPU case to leave kubelet + system headroom.
//
// Unknown num_gpus fall through to the 1-GPU defaults, which is the safest
// back-compat behavior. Submit() validates num_gpus before reaching here.
//
// This function is NO LONGER called by Submit() — each per-GPU WorkflowTemplate
// variant hardcodes its resources block (see
// gitops/platform/training/workflow-template{,-2gpu,-4gpu,-8gpu}.yaml and
// templateRefForGPUs below). We keep resourcesForGPUs as the Go-side source
// of truth that variant template authors MUST mirror: TestResourcesForGPUs
// pins the table, and future diagnostics endpoints (e.g. "what resources
// will my job request?") can call it directly without parsing gitops YAML.
// If this table changes, update all 4 variant template files in the same
// commit.
func resourcesForGPUs(numGPUs int) gpuResources {
	switch numGPUs {
	case 2:
		return gpuResources{CPU: "8", Memory: "64Gi"}
	case 4:
		return gpuResources{CPU: "16", Memory: "128Gi"}
	case 8:
		return gpuResources{CPU: "32", Memory: "240Gi"}
	default: // 1 or anything else falls back to the original single-GPU budget
		return gpuResources{CPU: "4", Memory: "32Gi"}
	}
}

// templateRefForGPUs maps a validated DDP world size to the matching
// WorkflowTemplate name. We use separate templates per num_gpus value
// because Argo Workflows validates resources.requests Quantity strings
// against a regex BEFORE substituting {{workflow.parameters.X}}
// placeholders — so parameterizing nvidia.com/gpu / cpu / memory with
// workflow params gets rejected at submission time with:
//
//	malformed workflow template ...: quantities must match the regular
//	expression '^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$'
//
// See argo-workflows#10362 and argo-workflows#12941 (both closed without
// fix as of v3.7). The family of variant templates lives in
// gitops/platform/training/workflow-template{,-2gpu,-4gpu,-8gpu}.yaml.
//
// Submit() guarantees numGPUs is in validNumGPUs before calling here,
// so the default branch is defense-in-depth only. Any future addition
// to validNumGPUs (e.g. 16) MUST also add a case here AND create a
// corresponding workflow-template-NNNgpu.yaml file — otherwise this
// function silently falls back to the 1-GPU template and the submitted
// job runs at the wrong size. TestEveryValidNumGPUsHasTemplate catches
// that footgun at test time.
func templateRefForGPUs(numGPUs int) string {
	switch numGPUs {
	case 2:
		return "lora-training-2gpu"
	case 4:
		return "lora-training-4gpu"
	case 8:
		return "lora-training-8gpu"
	default:
		return "lora-training"
	}
}

// validNumGPUs is the allow-list of DDP world sizes. Restricted to
// powers of 2 up to 8 because p4d.24xlarge has 8 A100s and ai-toolkit's
// DDP wrapper scales near-linearly on NVLink up to 4; 8 is supported for
// full-node single-tenant runs. Values outside this set are rejected by
// Submit rather than silently rounded.
var validNumGPUs = map[int]bool{1: true, 2: true, 4: true, 8: true}

// TrainingService provides business logic for LoRA training job management.
//
// mlflowClient and k8sClient are optional — if nil, GetMetrics and
// TailTrainingLogs return a "not configured" error but submit/get/list/cancel
// continue to work.  This keeps the service usable in test environments that
// don't run MLflow or grant pod-log RBAC.
type TrainingService struct {
	argoClient   *argo.Client
	s3Client     *s3client.Client
	mlflowClient *mlflow.Client
	k8sClient    *k8s.Client
	mlflowUIURL  string // browser-facing MLflow URL (e.g. Tailscale hostname)
}

// NewTrainingService creates a new TrainingService.  mlflowClient and
// k8sClient may be nil; the metric/log methods will report that gracefully.
func NewTrainingService(
	argoClient *argo.Client,
	s3Client *s3client.Client,
	mlflowClient *mlflow.Client,
	k8sClient *k8s.Client,
	mlflowUIURL string,
) *TrainingService {
	return &TrainingService{
		argoClient:   argoClient,
		s3Client:     s3Client,
		mlflowClient: mlflowClient,
		k8sClient:    k8sClient,
		mlflowUIURL:  strings.TrimRight(mlflowUIURL, "/"),
	}
}

// Client returns the underlying Argo Workflow client.
func (s *TrainingService) Client() *argo.Client {
	return s.argoClient
}

// Submit creates and submits a new LoRA training workflow.
// It resolves the preset to concrete parameters and submits an Argo Workflow.
func (s *TrainingService) Submit(ctx context.Context, req SubmitTrainingRequest) (*TrainingJob, error) {
	// Resolve training parameters from preset or custom
	var params TrainingParams
	if req.Preset == "custom" {
		if req.CustomParams == nil {
			return nil, fmt.Errorf("custom preset requires custom_params")
		}
		params = *req.CustomParams
	} else {
		preset, ok := presetConfig[req.Preset]
		if !ok {
			return nil, fmt.Errorf("unknown preset: %s (valid: character-quick, character-quality, style, object, qwen-style, qwen-character, custom)", req.Preset)
		}
		params = preset
	}

	// Validate required fields
	if req.DatasetID == "" {
		return nil, fmt.Errorf("dataset_id is required")
	}
	if req.BaseModel == "" {
		return nil, fmt.Errorf("base_model is required")
	}
	if req.LoRAName == "" {
		return nil, fmt.Errorf("lora_name is required")
	}

	// Resolve num_gpus. Zero (unset) defaults to 1 for HTTP back-compat;
	// the MCP start_training tool applies its own faster default (4) before
	// calling us — see mcp/tools.go.
	numGPUs := req.NumGPUs
	if numGPUs == 0 {
		numGPUs = 1
	}
	if !validNumGPUs[numGPUs] {
		return nil, fmt.Errorf("num_gpus must be one of 1, 2, 4, 8 (got %d)", numGPUs)
	}

	// Pick the per-GPU WorkflowTemplate variant. Quantity fields can't be
	// parameterized (see templateRefForGPUs docstring), so we select one of
	// lora-training / lora-training-2gpu / lora-training-4gpu / lora-training-8gpu
	// at submit time and the chosen template hardcodes the matching
	// nvidia.com/gpu, cpu, and memory values. The
	// "comfyui.jamandtea.net/job-type=lora-training" label below stays
	// constant across all variants so List() still finds every run.
	templateName := templateRefForGPUs(numGPUs)

	// Resolve training type: explicit param > dataset metadata > preset default.
	// Training-type controls the captioning mode (caption.py --mode) and
	// registry metadata (register.py --training-type). It must be one of
	// "character", "style", "object".
	trainingType := req.TrainingType
	if trainingType == "" {
		// Read dataset metadata to infer type. The dataset already knows
		// whether it's a style/character/object dataset (set at creation).
		metaKey := fmt.Sprintf("datasets/%s/metadata.json", req.DatasetID)
		var meta datasetMetadata
		if err := s.s3Client.GetJSON(ctx, metaKey, &meta); err == nil && meta.Type != "" {
			trainingType = meta.Type
		}
	}
	if trainingType == "" {
		trainingType = presetToTrainingType(req.Preset)
	}

	// Build Argo workflow parameters. num-gpus / cpu-request / memory-request
	// used to be passed as workflow params but are now baked into each
	// variant template (see templateRefForGPUs) — passing them now would be
	// a no-op at best and a validation error at worst, since the variant
	// templates don't declare those parameters.
	workflowParams := map[string]string{
		"dataset-id":        req.DatasetID,
		"base-model":        req.BaseModel,
		"trigger-word":      req.TriggerWord,
		"lora-name":         req.LoRAName,
		"training-type":     trainingType,
		"steps":             fmt.Sprintf("%d", params.Steps),
		"learning-rate":     params.LearningRate,
		"lora-rank":         fmt.Sprintf("%d", params.LoRArank),
		"resolution":        fmt.Sprintf("%d", params.Resolution),
		"mlflow-experiment": req.MLflowExperiment,
	}

	if req.SkipCaption {
		workflowParams["skip-caption"] = "true"
	} else {
		workflowParams["skip-caption"] = "false"
	}
	if params.SampleInterval > 0 {
		workflowParams["sample-interval"] = fmt.Sprintf("%d", params.SampleInterval)
	}
	if params.SamplePrompts != "" {
		workflowParams["sample-prompts"] = params.SamplePrompts
	}
	if params.CheckpointingSteps > 0 {
		workflowParams["checkpointing-steps"] = fmt.Sprintf("%d", params.CheckpointingSteps)
	}

	// Labels for querying later. The job-type label is intentionally the
	// same string ("lora-training") for every variant template so that the
	// List() label selector below finds 1/2/4/8-GPU runs uniformly.
	labels := map[string]string{
		"comfyui.jamandtea.net/job-type":   "lora-training",
		"comfyui.jamandtea.net/dataset-id": req.DatasetID,
		"comfyui.jamandtea.net/lora-name":  req.LoRAName,
	}

	workflowName, err := s.argoClient.SubmitFromTemplate(ctx, templateName, workflowParams, labels)
	if err != nil {
		return nil, fmt.Errorf("submitting training workflow: %w", err)
	}

	return &TrainingJob{
		WorkflowName: workflowName,
		DatasetID:    req.DatasetID,
		LoRAName:     req.LoRAName,
		BaseModel:    req.BaseModel,
		Preset:       req.Preset,
		NumGPUs:      numGPUs,
		Status:       "Pending",
	}, nil
}

// Get returns detailed status for a training job.
func (s *TrainingService) Get(ctx context.Context, workflowName string) (*TrainingJob, error) {
	status, err := s.argoClient.GetStatus(ctx, workflowName)
	if err != nil {
		return nil, fmt.Errorf("getting training job %s: %w", workflowName, err)
	}

	job := &TrainingJob{
		WorkflowName: status.Name,
		Status:       status.Phase,
		StartedAt:    status.StartedAt,
		FinishedAt:   status.FinishedAt,
		Message:      status.Message,
	}

	// Populate job metadata from workflow labels and parameters.
	// Always available, even during Running jobs (unlike Argo output
	// parameters which only appear after step completion).
	job.DatasetID = status.Labels["comfyui.jamandtea.net/dataset-id"]
	job.LoRAName = status.Labels["comfyui.jamandtea.net/lora-name"]
	job.BaseModel = status.Parameters["base-model"]
	job.Preset = status.Parameters["training-type"]

	// Extract step information and pick up the MLflow run metadata that the
	// train-lora step emits as Argo output parameters.
	for _, node := range status.Nodes {
		if node.DisplayName != "" {
			job.Steps = append(job.Steps, TrainingStep{
				Name:  node.DisplayName,
				Phase: node.Phase,
			})
		}
		if node.TemplateName == "train-lora" && node.Outputs != nil {
			if v := node.Outputs["mlflow-run-id"]; v != "" {
				job.MLflowRunID = v
			}
			if v := node.Outputs["mlflow-run-url"]; v != "" {
				job.MLflowRunURL = v
			}
		}
	}

	// If the MLflow link isn't available from Argo outputs (job still
	// running), try to resolve it by querying MLflow for a run tagged
	// with this workflow name.
	if job.MLflowRunID == "" && s.mlflowClient != nil && s.mlflowClient.Available() {
		if run, err := s.mlflowClient.SearchRunByTag(ctx, "argo_workflow_name", workflowName); err == nil && run != nil {
			job.MLflowRunID = run.RunID
			job.MLflowRunURL = s.buildMLflowRunURL(run.ExperimentID, run.RunID)
		}
	}

	return job, nil
}

func (s *TrainingService) buildMLflowRunURL(experimentID, runID string) string {
	base := s.mlflowUIURL
	if base == "" {
		base = s.mlflowClient.BaseURL()
	}
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/#/experiments/%s/runs/%s", base, experimentID, runID)
}

// List returns summaries of all training jobs by merging Argo active
// workflows (real-time status) with MLflow historical runs (survive Argo GC).
// Deduplicates by argo_workflow_name tag.
func (s *TrainingService) List(ctx context.Context) ([]TrainingJobSummary, error) {
	seen := make(map[string]bool)
	var summaries []TrainingJobSummary

	// Active jobs from Argo (real-time status for Running/Pending)
	workflows, err := s.argoClient.List(ctx, "comfyui.jamandtea.net/job-type=lora-training")
	if err != nil {
		return nil, fmt.Errorf("listing training jobs: %w", err)
	}
	for _, wf := range workflows {
		seen[wf.Name] = true
		summaries = append(summaries, TrainingJobSummary{
			WorkflowName: wf.Name,
			DatasetID:    wf.Labels["comfyui.jamandtea.net/dataset-id"],
			LoRAName:     wf.Labels["comfyui.jamandtea.net/lora-name"],
			Status:       wf.Phase,
			StartedAt:    wf.StartedAt,
			FinishedAt:   wf.FinishedAt,
		})
	}

	// Historical runs from MLflow (durable, survives Argo GC)
	if s.mlflowClient != nil && s.mlflowClient.Available() {
		runs, err := s.mlflowClient.SearchRuns(ctx, nil, "tags.backend != ''", 100)
		if err == nil {
			for _, run := range runs {
				wfName := run.Tags["argo_workflow_name"]
				if wfName != "" && seen[wfName] {
					continue // already have this from Argo
				}
				status := mlflowStatusToPhase(run.Status)
				startedAt := ""
				finishedAt := ""
				if run.StartTimeMs > 0 {
					startedAt = time.UnixMilli(run.StartTimeMs).UTC().Format(time.RFC3339)
				}
				if run.EndTimeMs > 0 {
					finishedAt = time.UnixMilli(run.EndTimeMs).UTC().Format(time.RFC3339)
				}
				summaries = append(summaries, TrainingJobSummary{
					WorkflowName: wfName,
					DatasetID:    run.Tags["dataset_id"],
					LoRAName:     run.Params["output_name"],
					BaseModel:    run.Tags["base_model"],
					Status:       status,
					StartedAt:    startedAt,
					FinishedAt:   finishedAt,
					MLflowRunID:  run.RunID,
					MLflowRunURL: s.buildMLflowRunURL(run.ExperimentID, run.RunID),
				})
			}
		}
	}

	return summaries, nil
}

func mlflowStatusToPhase(status string) string {
	switch status {
	case "FINISHED":
		return "Succeeded"
	case "FAILED":
		return "Failed"
	case "RUNNING":
		return "Running"
	case "KILLED":
		return "Failed"
	default:
		return status
	}
}

// Cancel stops a running training job.
func (s *TrainingService) Cancel(ctx context.Context, workflowName string) error {
	if err := s.argoClient.Cancel(ctx, workflowName); err != nil {
		return fmt.Errorf("canceling training job %s: %w", workflowName, err)
	}
	return nil
}

// TrainingMetrics is a compact, agent-readable summary of a run's metrics.
// It bundles run-level metadata with per-series summary stats that let a
// caller answer "how is this training going?" without fetching every point
// themselves.
type TrainingMetrics struct {
	WorkflowName   string            `json:"workflow_name"`
	RunID          string            `json:"run_id"`
	RunURL         string            `json:"run_url,omitempty"`
	RunStatus      string            `json:"run_status"`
	ElapsedSeconds int64             `json:"elapsed_seconds"`
	Params         map[string]string `json:"params,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
	// Series holds per-step histories for metrics where step-by-step trend
	// matters (loss, lr).  Keys match MLflow metric names.
	Series map[string]*MetricSeries `json:"series,omitempty"`
	// Latest is every other metric on the run that we didn't pull a full
	// history for (e.g. MLflow's system/gpu_* / system/cpu_* samples).
	// The value is the single most recent sample seen.
	Latest map[string]LatestMetric `json:"latest,omitempty"`
}

// MetricSeries summarises a per-step metric history.  Stats are computed
// client-side so the caller can read "how is loss trending" at a glance.
type MetricSeries struct {
	Key           string  `json:"key"`
	PointCount    int     `json:"point_count"`
	LatestStep    int64   `json:"latest_step"`
	Latest        float64 `json:"latest"`
	Smoothed      float64 `json:"smoothed"`       // EMA α=0.1 over the full series
	RollingAvg50  float64 `json:"rolling_avg_50"` // mean of last 50 points
	Min           float64 `json:"min"`
	Max           float64 `json:"max"`
	FirstHalfMean float64 `json:"first_half_mean"`
	LastHalfMean  float64 `json:"last_half_mean"`
	// Recent is a truncated view of the last ~30 points for spot inspection
	// without flooding the agent with a 2500-point array.
	Recent []mlflow.MetricPoint `json:"recent,omitempty"`
}

// LatestMetric is a single most-recent sample of a metric.
type LatestMetric struct {
	Value float64 `json:"value"`
	Step  int64   `json:"step"`
}

// historySeriesKeys is the allow-list of metrics we pull full step-by-step
// histories for.  Everything else on the run is reported as LatestMetric.
// We deliberately skip MLflow system/* samples here because they're sampled
// on wall-clock intervals (not steps), and the latest value is what the
// agent actually cares about.
var historySeriesKeys = []string{"loss", "lr"} // names the trainer logs (trainer/loop.py)

// GetMetrics fetches the MLflow run for a training job and builds a
// TrainingMetrics summary.  It first resolves workflow → MLflow run ID via
// the train-lora step's Argo output parameters, then calls MLflow for the
// run info and per-metric histories.
func (s *TrainingService) GetMetrics(ctx context.Context, workflowName string) (*TrainingMetrics, error) {
	if s.mlflowClient == nil || !s.mlflowClient.Available() {
		return nil, fmt.Errorf("MLflow client not configured on platform-service")
	}

	job, err := s.Get(ctx, workflowName)
	if err != nil {
		return nil, err
	}
	if job.MLflowRunID == "" {
		return nil, fmt.Errorf("workflow %s has no MLflow run yet (train-lora step may not have started)", workflowName)
	}

	run, err := s.mlflowClient.GetRun(ctx, job.MLflowRunID)
	if err != nil {
		return nil, fmt.Errorf("fetching MLflow run %s: %w", job.MLflowRunID, err)
	}

	out := &TrainingMetrics{
		WorkflowName: workflowName,
		RunID:        run.RunID,
		RunURL:       job.MLflowRunURL,
		RunStatus:    run.Status,
		Params:       run.Params,
		Tags:         run.Tags,
		Series:       make(map[string]*MetricSeries),
		Latest:       make(map[string]LatestMetric),
	}
	if run.StartTimeMs > 0 {
		end := run.EndTimeMs
		if end == 0 {
			// Still running — measure against "now" using the latest metric
			// timestamp we've seen, so we don't depend on the service and
			// MLflow clocks agreeing perfectly.
			var latest int64
			for _, m := range run.LatestMetrics {
				if m.TimestampMs > latest {
					latest = m.TimestampMs
				}
			}
			if latest > 0 {
				end = latest
			}
		}
		if end > run.StartTimeMs {
			out.ElapsedSeconds = (end - run.StartTimeMs) / 1000
		}
	}

	// Fetch full history for the trend-worthy metrics, summarise them, and
	// keep the last 30 points for spot inspection.
	wanted := make(map[string]struct{}, len(historySeriesKeys))
	for _, k := range historySeriesKeys {
		wanted[k] = struct{}{}
		if _, ok := run.LatestMetrics[k]; !ok {
			// Metric not present on this run (e.g. lr before the
			// first commit) — skip history fetch.
			continue
		}
		points, err := s.mlflowClient.GetMetricHistory(ctx, run.RunID, k)
		if err != nil {
			return nil, fmt.Errorf("fetching %s history: %w", k, err)
		}
		if len(points) == 0 {
			continue
		}
		out.Series[k] = summariseSeries(k, points)
	}

	// Everything else on the run goes into Latest as a single sample.
	for key, mp := range run.LatestMetrics {
		if _, ok := wanted[key]; ok {
			continue
		}
		out.Latest[key] = LatestMetric{Value: mp.Value, Step: mp.Step}
	}

	return out, nil
}

// summariseSeries derives per-series summary stats for trend assessment.
func summariseSeries(key string, points []mlflow.MetricPoint) *MetricSeries {
	// Ensure ascending by step — MLflow usually returns sorted but we don't
	// want the EMA / rolling-average stats at the mercy of server ordering.
	sort.Slice(points, func(i, j int) bool { return points[i].Step < points[j].Step })

	series := &MetricSeries{
		Key:        key,
		PointCount: len(points),
		LatestStep: points[len(points)-1].Step,
		Latest:     points[len(points)-1].Value,
		Min:        math.Inf(1),
		Max:        math.Inf(-1),
	}

	const alpha = 0.1
	ema := points[0].Value
	sum := 0.0
	for _, p := range points {
		ema = alpha*p.Value + (1-alpha)*ema
		sum += p.Value
		if p.Value < series.Min {
			series.Min = p.Value
		}
		if p.Value > series.Max {
			series.Max = p.Value
		}
	}
	series.Smoothed = ema

	// Rolling average of last 50 points (or fewer if series is shorter).
	window := 50
	if len(points) < window {
		window = len(points)
	}
	rollingSum := 0.0
	for _, p := range points[len(points)-window:] {
		rollingSum += p.Value
	}
	series.RollingAvg50 = rollingSum / float64(window)

	// First-half vs last-half means for a crude trend direction.
	mid := len(points) / 2
	if mid == 0 {
		mid = 1
	}
	firstHalf := 0.0
	for _, p := range points[:mid] {
		firstHalf += p.Value
	}
	series.FirstHalfMean = firstHalf / float64(mid)

	lastCount := len(points) - mid
	if lastCount > 0 {
		lastHalf := 0.0
		for _, p := range points[mid:] {
			lastHalf += p.Value
		}
		series.LastHalfMean = lastHalf / float64(lastCount)
	}

	// Keep only the last ~30 points so we don't balloon the response for an
	// agent that usually just wants the trend picture.
	tail := 30
	if len(points) < tail {
		tail = len(points)
	}
	series.Recent = points[len(points)-tail:]

	return series
}

// TailTrainingLogs fetches the last N lines of stdout from the train-lora
// pod of a given workflow.  Requires pods/log RBAC on the platform-service
// ServiceAccount (see gitops/platform/service/rbac.yaml).
func (s *TrainingService) TailTrainingLogs(ctx context.Context, workflowName string, tailLines int64) (string, error) {
	if s.k8sClient == nil {
		return "", fmt.Errorf("k8s client not configured on platform-service")
	}
	podName, err := s.k8sClient.FindTrainingPod(ctx, workflowName)
	if err != nil {
		return "", err
	}
	logs, err := s.k8sClient.GetPodLogs(ctx, podName, "main", tailLines)
	if err != nil {
		return "", fmt.Errorf("fetching logs for pod %s: %w", podName, err)
	}
	return logs, nil
}

// Checkpoint represents a training checkpoint available for download.
type Checkpoint struct {
	Name        string  `json:"name"`
	Step        int     `json:"step"`
	DownloadURL string  `json:"download_url"`
	S3Key       string  `json:"s3_key"`
	SizeMB      float64 `json:"size_mb"`
}

// ListCheckpoints returns available checkpoints for a training job with
// presigned download URLs for the LoRA weights in each checkpoint.
func (s *TrainingService) ListCheckpoints(ctx context.Context, workflowName string) ([]Checkpoint, error) {
	// Get the workflow to find the lora_name from labels
	status, err := s.argoClient.GetStatus(ctx, workflowName)
	if err != nil {
		return nil, fmt.Errorf("getting workflow status: %w", err)
	}
	loraName := status.Labels["comfyui.jamandtea.net/lora-name"]
	if loraName == "" {
		return nil, fmt.Errorf("workflow %s has no lora-name label", workflowName)
	}

	// List all objects under the workflow-namespaced checkpoints prefix
	prefix := fmt.Sprintf("outputs/%s/%s/checkpoints/", loraName, workflowName)
	objects, err := s.s3Client.ListObjects(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("listing checkpoints: %w", err)
	}

	// Group by checkpoint directory and find the safetensors file in each
	type cpInfo struct {
		key  string
		size int64
		step int
	}
	checkpointMap := make(map[string]*cpInfo)
	for _, obj := range objects {
		if !strings.HasSuffix(obj.Key, ".safetensors") {
			continue
		}
		// Key format: outputs/{name}/checkpoints/checkpoint-{step}/pytorch_lora_weights.safetensors
		parts := strings.Split(obj.Key, "/")
		for _, part := range parts {
			if strings.HasPrefix(part, "checkpoint-") {
				stepStr := strings.TrimPrefix(part, "checkpoint-")
				step, _ := strconv.Atoi(stepStr)
				checkpointMap[part] = &cpInfo{
					key:  obj.Key,
					size: obj.Size,
					step: step,
				}
				break
			}
		}
	}

	// Convert to sorted slice
	var checkpoints []Checkpoint
	for name, info := range checkpointMap {
		url, err := s.s3Client.PresignGet(ctx, info.key, 1*time.Hour)
		if err != nil {
			continue // skip checkpoints we can't presign
		}
		checkpoints = append(checkpoints, Checkpoint{
			Name:        name,
			Step:        info.step,
			DownloadURL: url,
			S3Key:       info.key,
			SizeMB:      float64(info.size) / (1024 * 1024),
		})
	}
	sort.Slice(checkpoints, func(i, j int) bool {
		return checkpoints[i].Step < checkpoints[j].Step
	})

	if checkpoints == nil {
		checkpoints = []Checkpoint{}
	}
	return checkpoints, nil
}
