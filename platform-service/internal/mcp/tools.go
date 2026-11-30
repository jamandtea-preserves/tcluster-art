// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/service"
)

// registerTools registers all MCP tools on the server.
func (s *Server) registerTools() {
	// Instance management
	s.registerListInstances()
	s.registerStartInstance()
	s.registerStopInstance()

	// Workspace management
	s.registerListWorkspaces()
	s.registerCreateWorkspace()

	// GPU status
	s.registerGPUSummary()

	// Datasets
	s.registerListDatasets()
	s.registerCreateDataset()
	s.registerGetUploadURLs()
	s.registerUpdateCaption()
	s.registerAutoCaption()

	// Training
	s.registerStartTraining()
	s.registerTrainingStatus()
	s.registerListTrainingJobs()
	s.registerTrainingMetrics()
	s.registerTrainingLogs()

	// LoRAs
	s.registerListLoRAs()

	// Model management
	s.registerListAllModels()
	s.registerDownloadModel()
	s.registerDownloadStatus()

	// Dispatcher endpoints
	s.registerListEndpoints()

	// Dispatcher pool management
	s.registerListPools()
	s.registerPoolAdvisor()
	s.registerListProductionWorkflows()
	s.registerGenerateImage()

	// Workflow deployment: opt-in (ENABLE_DEPLOY_WORKFLOW=true), because it
	// pushes to the GitOps repository. Without it, workflows are deployed
	// by committing them by hand (docs/guides/dispatcher.md).
	if s.enableDeployWorkflow {
		s.registerDeployWorkflow()
		s.registerDeployWorkflowStatus()
	}
}

// --- Instance tools ---

type emptyInput struct{}

func (s *Server) registerListInstances() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_instances",
		Description: "List all ComfyUI dev instances with their status, workspace name, and URL. Use this to see what instances are available and which are running.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		instances, err := s.instanceService.List(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to list instances: %v", err)), nil
		}

		if len(instances) == 0 {
			return textResult("No instances found. Use create_workspace and start_instance to create one."), nil
		}

		var lines []string
		for _, inst := range instances {
			line := fmt.Sprintf("- %s: %s", inst.Workspace, inst.Status)
			if inst.URL != "" {
				line += fmt.Sprintf(" (%s)", inst.URL)
			}
			lines = append(lines, line)
		}
		return textResult("Instances:\n" + strings.Join(lines, "\n")), nil
	})
}

type startInstanceInput struct {
	Workspace string `json:"workspace" jsonschema:"The workspace name to start an instance for"`
}

func (s *Server) registerStartInstance() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "start_instance",
		Description: "Start a ComfyUI instance for a workspace. Creates the deployment if it doesn't exist, or scales it to 1 replica. GPU nodes may take 3-5 minutes to provision if cold.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[startInstanceInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.Workspace == "" {
			return errorResult("workspace is required"), nil
		}

		if err := s.instanceService.Start(ctx, params.Arguments.Workspace); err != nil {
			return errorResult(fmt.Sprintf("failed to start instance: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Instance for workspace %q is starting. It may take a few minutes for the GPU node to provision and the pod to become ready.", params.Arguments.Workspace)), nil
	})
}

type stopInstanceInput struct {
	Workspace string `json:"workspace" jsonschema:"The workspace name to stop"`
}

func (s *Server) registerStopInstance() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "stop_instance",
		Description: "Stop a running ComfyUI instance by scaling its deployment to 0 replicas. The workspace data is preserved.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[stopInstanceInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.Workspace == "" {
			return errorResult("workspace is required"), nil
		}

		if err := s.instanceService.Stop(ctx, params.Arguments.Workspace); err != nil {
			return errorResult(fmt.Sprintf("failed to stop instance: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Instance for workspace %q has been stopped.", params.Arguments.Workspace)), nil
	})
}

// --- Workspace tools ---

func (s *Server) registerListWorkspaces() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_workspaces",
		Description: "List all workspaces. Each workspace has a persistent volume for custom nodes and outputs.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		workspaces, err := s.workspaceService.List(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to list workspaces: %v", err)), nil
		}

		if len(workspaces) == 0 {
			return textResult("No workspaces found. Use create_workspace to create one."), nil
		}

		var lines []string
		for _, ws := range workspaces {
			line := fmt.Sprintf("- %s (created: %s", ws.Name, ws.Created)
			if ws.HasInstance {
				line += ", has instance"
			}
			line += ")"
			lines = append(lines, line)
		}
		return textResult("Workspaces:\n" + strings.Join(lines, "\n")), nil
	})
}

type createWorkspaceInput struct {
	Name string `json:"name" jsonschema:"Workspace name (lowercase alphanumeric with hyphens, 1-63 chars)"`
}

func (s *Server) registerCreateWorkspace() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "create_workspace",
		Description: "Create a new workspace. This provisions a persistent volume claim for the workspace's custom nodes and outputs.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[createWorkspaceInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.Name == "" {
			return errorResult("name is required"), nil
		}

		if err := s.workspaceService.Create(ctx, params.Arguments.Name); err != nil {
			return errorResult(fmt.Sprintf("failed to create workspace: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Workspace %q created. Use start_instance to launch a ComfyUI instance.", params.Arguments.Name)), nil
	})
}

// --- GPU tools ---

func (s *Server) registerGPUSummary() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "gpu_summary",
		Description: "Get the current GPU node capacity: how many GPU spot instances are provisioned and how many are ready.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		summary, err := s.instanceService.GPUSummary(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to get GPU summary: %v", err)), nil
		}

		return textResult(fmt.Sprintf("GPU nodes: %d ready / %d total\n\nNote: GPU nodes are L40S spot instances. If 0 are ready, starting an instance will trigger node provisioning (3-5 min).", summary.Ready, summary.Total)), nil
	})
}

// --- Dataset tools ---

func (s *Server) registerListDatasets() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_datasets",
		Description: "List all training datasets with their name, type, trigger word, image count, and status.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		datasets, err := s.datasetService.List(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to list datasets: %v", err)), nil
		}

		if len(datasets) == 0 {
			return textResult("No datasets found. Use create_dataset to create one."), nil
		}

		var lines []string
		for _, ds := range datasets {
			line := fmt.Sprintf("- %s (id: %s, type: %s, trigger: %q, images: %d, status: %s)",
				ds.Name, ds.ID, ds.Type, ds.TriggerWord, ds.ImageCount, ds.Status)
			lines = append(lines, line)
		}
		return textResult("Datasets:\n" + strings.Join(lines, "\n")), nil
	})
}

type createDatasetInput struct {
	Name        string `json:"name" jsonschema:"Human-readable name for the dataset"`
	Type        string `json:"type" jsonschema:"Dataset type: character, style, or object"`
	TriggerWord string `json:"trigger_word" jsonschema:"The trigger word that activates the LoRA in prompts"`
}

func (s *Server) registerCreateDataset() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "create_dataset",
		Description: "Create a new training dataset. After creation, use get_upload_urls to get presigned URLs for uploading images directly to S3.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[createDatasetInput]) (*mcp.CallToolResultFor[any], error) {
		args := params.Arguments
		if args.Name == "" {
			return errorResult("name is required"), nil
		}
		if args.Type == "" {
			return errorResult("type is required (character, style, or object)"), nil
		}

		dataset, err := s.datasetService.Create(ctx, args.Name, args.Type, args.TriggerWord)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to create dataset: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Dataset created:\n- ID: %s\n- Name: %s\n- Type: %s\n- Trigger word: %q\n\nNext: use get_upload_urls with this dataset_id to get presigned URLs for uploading images.",
			dataset.ID, dataset.Name, dataset.Type, dataset.TriggerWord)), nil
	})
}

type getUploadURLsInput struct {
	DatasetID string   `json:"dataset_id" jsonschema:"The dataset ID to upload images to"`
	Filenames []string `json:"filenames" jsonschema:"List of image filenames to upload"`
}

func (s *Server) registerGetUploadURLs() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "get_upload_urls",
		Description: "Generate presigned S3 PUT URLs for uploading images to a dataset. Returns one URL per filename. Maximum 500 images per dataset. Upload images with HTTP PUT to each URL.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[getUploadURLsInput]) (*mcp.CallToolResultFor[any], error) {
		args := params.Arguments
		if args.DatasetID == "" {
			return errorResult("dataset_id is required"), nil
		}
		if len(args.Filenames) == 0 {
			return errorResult("filenames is required and must not be empty"), nil
		}

		urls, err := s.datasetService.GenerateUploadURLs(ctx, args.DatasetID, args.Filenames)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to generate upload URLs: %v", err)), nil
		}

		data, _ := json.MarshalIndent(urls, "", "  ")
		return textResult(fmt.Sprintf("Presigned upload URLs (valid for 15 minutes):\n%s\n\nUpload each file with: PUT <url> with the image file as the request body.", string(data))), nil
	})
}

type updateCaptionInput struct {
	DatasetID string `json:"dataset_id" jsonschema:"The dataset ID"`
	ImageName string `json:"image_name" jsonschema:"The image filename to update the caption for"`
	Caption   string `json:"caption" jsonschema:"The new caption text"`
}

func (s *Server) registerUpdateCaption() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "update_caption",
		Description: "Update the caption for a specific image in a dataset. Captions are used during LoRA training to teach the model what each image represents.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[updateCaptionInput]) (*mcp.CallToolResultFor[any], error) {
		args := params.Arguments
		if args.DatasetID == "" || args.ImageName == "" || args.Caption == "" {
			return errorResult("dataset_id, image_name, and caption are all required"), nil
		}

		if err := s.datasetService.UpdateCaption(ctx, args.DatasetID, args.ImageName, args.Caption); err != nil {
			return errorResult(fmt.Sprintf("failed to update caption: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Caption updated for %s.", args.ImageName)), nil
	})
}

type autoCaptionInput struct {
	DatasetID string `json:"dataset_id" jsonschema:"The dataset ID to auto-caption"`
}

func (s *Server) registerAutoCaption() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "auto_caption",
		Description: "Trigger automatic captioning on a dataset using JoyCaption. Sets the dataset status to 'captioning' and submits a dataset-caption Argo workflow on a GPU node. Training can also caption first (start_training with skip_caption=false).",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[autoCaptionInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.DatasetID == "" {
			return errorResult("dataset_id is required"), nil
		}

		datasetID, err := s.datasetService.TriggerCaptioning(ctx, params.Arguments.DatasetID)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to trigger captioning: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Captioning workflow %s submitted. Dataset status is 'captioning'.", datasetID)), nil
	})
}

// --- Training tools ---

type startTrainingInput struct {
	DatasetID        string `json:"dataset_id" jsonschema:"The dataset ID to train on"`
	BaseModel        string `json:"base_model" jsonschema:"Base model to train from (e.g. FLUX.1-dev, Qwen/Qwen-Image)"`
	Preset           string `json:"preset" jsonschema:"Training preset: character-quick, character-quality, style, object, qwen-style, qwen-character, or custom"`
	LoRAName         string `json:"lora_name" jsonschema:"Name for the output LoRA model"`
	TriggerWord      string `json:"trigger_word,omitempty" jsonschema:"Trigger word for the LoRA (defaults to dataset trigger word)"`
	SkipCaption      bool   `json:"skip_caption,omitempty" jsonschema:"Skip auto-captioning step (use if captions already exist)"`
	Steps            int    `json:"steps,omitempty" jsonschema:"Number of training steps (only for custom preset)"`
	LearningRate     string `json:"learning_rate,omitempty" jsonschema:"Learning rate (only for custom preset)"`
	LoRARank         int    `json:"lora_rank,omitempty" jsonschema:"LoRA rank (only for custom preset)"`
	Resolution       int    `json:"resolution,omitempty" jsonschema:"Training resolution (only for custom preset)"`
	NumGPUs          int    `json:"num_gpus,omitempty" jsonschema:"Number of GPUs for DDP training: 1, 2, 4, or 8. Default 4 (recommended — cuts a Qwen LoRA run from ~2h to ~30min via DDP on NVLink-connected A100s). Use 1 for very small datasets (<10 images) where DDP overhead dominates, or when GPU capacity is tight. Values other than 1/2/4/8 are rejected."`
	TrainingType     string `json:"training_type,omitempty" jsonschema:"Caption mode and registry type: character, style, or object. Defaults to the dataset's type if unset. Override when using custom preset on a dataset whose type doesn't match the intended LoRA use."`
	MLflowExperiment string `json:"mlflow_experiment,omitempty" jsonschema:"Group runs into one MLflow experiment for comparison (e.g. lora/mystyle-exploration). When empty, each LoRA gets its own experiment."`
}

func (s *Server) registerStartTraining() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "start_training",
		Description: "Submit a LoRA training job. This creates an Argo Workflow that runs captioning (optional), training, and registration steps. Presets: character-quick (~15min @ 1 GPU, ~4min @ 4 GPUs), character-quality (~35min/~9min), style (~25min/~7min), object (~20min/~5min), qwen-style (~40min/~10min), qwen-character (~30min/~8min), custom. Multi-GPU via num_gpus (default 4). For Qwen models use base_model='Qwen/Qwen-Image' with a qwen-* preset.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[startTrainingInput]) (*mcp.CallToolResultFor[any], error) {
		args := params.Arguments
		if args.DatasetID == "" || args.BaseModel == "" || args.Preset == "" || args.LoRAName == "" {
			return errorResult("dataset_id, base_model, preset, and lora_name are all required"), nil
		}

		// Default num_gpus to 4 for MCP callers. The service layer defaults
		// to 1 for HTTP back-compat (and the UI always sends an explicit
		// value), but agents invoking this tool benefit from the faster
		// default — a Qwen LoRA run drops from ~2h to ~30min, and on the
		// rare occasion 4 GPUs aren't free the pod queues rather than
		// fails. Callers can still set num_gpus=1 explicitly.
		numGPUs := args.NumGPUs
		if numGPUs == 0 {
			numGPUs = 4
		}

		svcReq := service.SubmitTrainingRequest{
			DatasetID:        args.DatasetID,
			BaseModel:        args.BaseModel,
			Preset:           args.Preset,
			LoRAName:         args.LoRAName,
			TriggerWord:      args.TriggerWord,
			SkipCaption:      args.SkipCaption,
			NumGPUs:          numGPUs,
			TrainingType:     args.TrainingType,
			MLflowExperiment: args.MLflowExperiment,
		}

		// Set custom params if preset is custom
		if args.Preset == "custom" {
			svcReq.CustomParams = &service.TrainingParams{
				Steps:        args.Steps,
				LearningRate: args.LearningRate,
				LoRArank:     args.LoRARank,
				Resolution:   args.Resolution,
			}
		}

		job, err := s.trainingService.Submit(ctx, svcReq)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to submit training: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Training job submitted:\n- Workflow: %s\n- LoRA name: %s\n- Base model: %s\n- Preset: %s\n- GPUs: %d\n- Status: %s\n\nUse training_status with workflow_name=%q to check progress.",
			job.WorkflowName, job.LoRAName, job.BaseModel, job.Preset, job.NumGPUs, job.Status, job.WorkflowName)), nil
	})
}

type trainingStatusInput struct {
	WorkflowName string `json:"workflow_name" jsonschema:"The Argo Workflow name to check status for"`
}

func (s *Server) registerTrainingStatus() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "training_status",
		Description: "Check the status of a LoRA training job. Shows the overall workflow phase and individual step statuses.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[trainingStatusInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.WorkflowName == "" {
			return errorResult("workflow_name is required"), nil
		}

		job, err := s.trainingService.Get(ctx, params.Arguments.WorkflowName)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to get training status: %v", err)), nil
		}

		var sb strings.Builder
		fmt.Fprintf(&sb, "Training job: %s\n", job.WorkflowName)
		fmt.Fprintf(&sb, "Status: %s\n", job.Status)
		if job.StartedAt != "" {
			fmt.Fprintf(&sb, "Started: %s\n", job.StartedAt)
		}
		if job.FinishedAt != "" {
			fmt.Fprintf(&sb, "Finished: %s\n", job.FinishedAt)
		}
		if job.Message != "" {
			fmt.Fprintf(&sb, "Message: %s\n", job.Message)
		}

		// MLflow run metadata is populated from the train-lora step's Argo
		// output parameters once the trainer pod has called mlflow.start_run.
		// It appears a few seconds into training and persists on completed
		// and failed runs.
		if job.MLflowRunID != "" {
			fmt.Fprintf(&sb, "MLflow run ID: %s\n", job.MLflowRunID)
		}
		if job.MLflowRunURL != "" {
			fmt.Fprintf(&sb, "MLflow run URL: %s\n", job.MLflowRunURL)
		}

		if len(job.Steps) > 0 {
			sb.WriteString("\nSteps:\n")
			for _, step := range job.Steps {
				fmt.Fprintf(&sb, "  - %s: %s\n", step.Name, step.Phase)
			}
		}

		if job.MLflowRunID != "" {
			sb.WriteString("\nFor a quantitative read on training progress, call training_metrics with the same workflow_name.\n")
		}

		return textResult(sb.String()), nil
	})
}

// --- list_training_jobs ---

func (s *Server) registerListTrainingJobs() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_training_jobs",
		Description: "List all LoRA training jobs (queued, running, completed, and failed) with their workflow name, LoRA name, dataset ID, status, and start/finish times. Use this to discover what to pass to training_status / training_metrics / training_logs.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		jobs, err := s.trainingService.List(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to list training jobs: %v", err)), nil
		}
		if len(jobs) == 0 {
			return textResult("No training jobs found. Use start_training to kick one off."), nil
		}
		var lines []string
		for _, j := range jobs {
			name := j.LoRAName
			if name == "" {
				name = j.WorkflowName
			}
			line := fmt.Sprintf("- %s (workflow: %s, dataset: %s, status: %s", name, j.WorkflowName, j.DatasetID, j.Status)
			if j.StartedAt != "" {
				line += ", started: " + j.StartedAt
			}
			if j.FinishedAt != "" {
				line += ", finished: " + j.FinishedAt
			}
			line += ")"
			lines = append(lines, line)
		}
		return textResult("Training jobs:\n" + strings.Join(lines, "\n")), nil
	})
}

// --- training_metrics ---

type trainingMetricsInput struct {
	WorkflowName string `json:"workflow_name" jsonschema:"The Argo Workflow name of the training job to fetch metrics for. Get it from list_training_jobs."`
}

func (s *Server) registerTrainingMetrics() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "training_metrics",
		Description: "Fetch MLflow metrics for a LoRA training job and return a quantitative summary: " +
			"per-step loss and learning-rate histories with smoothed (EMA) values, rolling averages, min/max, and " +
			"first-half vs last-half means for trend direction — plus latest GPU/CPU/RAM samples if system metrics " +
			"are being logged. Use this to answer 'how well is the training going?' without opening the MLflow UI. " +
			"Works on running, completed, and failed runs.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[trainingMetricsInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.WorkflowName == "" {
			return errorResult("workflow_name is required"), nil
		}
		metrics, err := s.trainingService.GetMetrics(ctx, params.Arguments.WorkflowName)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to fetch training metrics: %v", err)), nil
		}
		return textResult(formatTrainingMetrics(metrics)), nil
	})
}

// formatTrainingMetrics renders a TrainingMetrics struct as an agent-readable
// text summary. We lean into labeled fields over tables so downstream model
// reasoning is straightforward.
func formatTrainingMetrics(m *service.TrainingMetrics) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Training metrics: %s\n", m.WorkflowName)
	fmt.Fprintf(&sb, "MLflow run: %s (%s)\n", m.RunID, m.RunStatus)
	if m.RunURL != "" {
		fmt.Fprintf(&sb, "MLflow URL: %s\n", m.RunURL)
	}
	if m.ElapsedSeconds > 0 {
		fmt.Fprintf(&sb, "Elapsed: %s\n", formatDuration(m.ElapsedSeconds))
	}

	// Progress line derived from params.steps and the loss series latest step.
	if lossSeries, ok := m.Series["loss"]; ok {
		if totalStr, hasTotal := m.Params["steps"]; hasTotal {
			fmt.Fprintf(&sb, "Progress: step %d / %s\n", lossSeries.LatestStep, totalStr)
		} else {
			fmt.Fprintf(&sb, "Progress: step %d\n", lossSeries.LatestStep)
		}
	}

	// Emit series in a stable order so downstream diffs are readable.
	if len(m.Series) > 0 {
		sb.WriteString("\n")
		keys := make([]string, 0, len(m.Series))
		for k := range m.Series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeSeriesSummary(&sb, m.Series[k])
		}
	}

	// System metrics (mlflow system/*) and anything else not historised.
	if len(m.Latest) > 0 {
		sb.WriteString("\nLatest (non-history) metrics:\n")
		keys := make([]string, 0, len(m.Latest))
		for k := range m.Latest {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := m.Latest[k]
			fmt.Fprintf(&sb, "  %s: %g\n", k, v.Value)
		}
	}

	if len(m.Params) > 0 {
		sb.WriteString("\nRun params:\n")
		keys := make([]string, 0, len(m.Params))
		for k := range m.Params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&sb, "  %s: %s\n", k, m.Params[k])
		}
	}
	return sb.String()
}

func writeSeriesSummary(sb *strings.Builder, s *service.MetricSeries) {
	fmt.Fprintf(sb, "%s:\n", s.Key)
	fmt.Fprintf(sb, "  points: %d (latest step %d)\n", s.PointCount, s.LatestStep)
	fmt.Fprintf(sb, "  latest: %g\n", s.Latest)
	fmt.Fprintf(sb, "  smoothed (EMA α=0.1): %g\n", s.Smoothed)
	fmt.Fprintf(sb, "  last 50 avg: %g\n", s.RollingAvg50)
	fmt.Fprintf(sb, "  min / max: %g / %g\n", s.Min, s.Max)
	fmt.Fprintf(sb, "  first-half mean: %g\n", s.FirstHalfMean)
	fmt.Fprintf(sb, "  last-half mean: %g\n", s.LastHalfMean)
}

func formatDuration(seconds int64) string {
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	if seconds < 3600 {
		return fmt.Sprintf("%dm %ds", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%dh %dm", seconds/3600, (seconds%3600)/60)
}

// --- training_logs ---

type trainingLogsInput struct {
	WorkflowName string `json:"workflow_name" jsonschema:"The Argo Workflow name of the training job to fetch logs for. Get it from list_training_jobs."`
	TailLines    int64  `json:"tail_lines,omitempty" jsonschema:"Maximum number of log lines to return from the end of the stream. Defaults to 200 if omitted."`
}

func (s *Server) registerTrainingLogs() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "training_logs",
		Description: "Fetch stdout from the train-lora pod of a LoRA training job. Returns the last tail_lines lines " +
			"(default 200). Useful for post-mortem inspection on a failed run, or to check what the trainer is currently " +
			"doing (dataset download, ai-toolkit warmup, per-step logs). The pod must still exist — K8s garbage-collects " +
			"completed workflow pods after a retention window, so very old runs may not be readable.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[trainingLogsInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.WorkflowName == "" {
			return errorResult("workflow_name is required"), nil
		}
		tail := params.Arguments.TailLines
		if tail <= 0 {
			tail = 200
		}
		logs, err := s.trainingService.TailTrainingLogs(ctx, params.Arguments.WorkflowName, tail)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to fetch training logs: %v", err)), nil
		}
		if logs == "" {
			return textResult("(no log output)"), nil
		}
		return textResult(logs), nil
	})
}

// --- LoRA tools ---

func (s *Server) registerListLoRAs() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_loras",
		Description: "List all trained and registered LoRA models with their name, trigger word, base model, and status.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		loras, err := s.loraService.List(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to list LoRAs: %v", err)), nil
		}

		if len(loras) == 0 {
			return textResult("No LoRAs registered yet. Train one with start_training."), nil
		}

		var lines []string
		for _, l := range loras {
			line := fmt.Sprintf("- %s (trigger: %q, base: %s, status: %s)",
				l.Name, l.TriggerWord, l.BaseModel, l.Status)
			lines = append(lines, line)
		}
		return textResult("Registered LoRAs:\n" + strings.Join(lines, "\n")), nil
	})
}

// --- Model management tools ---

func (s *Server) registerListAllModels() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_all_models",
		Description: "List all model files on the shared EFS storage, grouped by folder (checkpoints, loras, vae, controlnet, clip, upscale_models, embeddings, text_encoders, diffusion_models). Shows file names and sizes.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		folders, err := s.modelService.ListAllModels(ctx)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to list models: %v", err)), nil
		}

		var sb strings.Builder
		totalFiles := 0
		for _, folder := range folders {
			if len(folder.Files) == 0 {
				continue
			}
			totalFiles += len(folder.Files)
			fmt.Fprintf(&sb, "\n%s/ (%d files):\n", folder.Folder, len(folder.Files))
			for _, f := range folder.Files {
				fmt.Fprintf(&sb, "  - %s (%.1f MB)\n", f.Path, f.SizeMB)
			}
		}

		if totalFiles == 0 {
			return textResult("No model files found on the shared storage. Use download_model to download models from HuggingFace or a URL."), nil
		}

		return textResult(fmt.Sprintf("Models on shared storage (%d total files):%s", totalFiles, sb.String())), nil
	})
}

type downloadModelInput struct {
	Source     string `json:"source" jsonschema:"HuggingFace model ID, HuggingFace URL, or direct download URL"`
	DestFolder string `json:"dest_folder" jsonschema:"Target folder: checkpoints, loras, vae, controlnet, clip, upscale_models, or embeddings"`
	Filename   string `json:"filename,omitempty" jsonschema:"Optional filename override for the downloaded file"`
}

func (s *Server) registerDownloadModel() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "download_model",
		Description: "Download a model from HuggingFace, CivitAI, or a direct URL to the shared EFS storage. Submits an Argo Workflow that handles the download. Supports HuggingFace model IDs (e.g. stabilityai/stable-diffusion-xl-base-1.0), HuggingFace URLs, CivitAI API download URLs (e.g. https://civitai.com/api/download/models/12345), or direct download URLs.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[downloadModelInput]) (*mcp.CallToolResultFor[any], error) {
		args := params.Arguments
		if args.Source == "" {
			return errorResult("source is required"), nil
		}
		if args.DestFolder == "" {
			return errorResult("dest_folder is required (checkpoints, loras, vae, controlnet, clip, upscale_models, embeddings, text_encoders, or diffusion_models)"), nil
		}

		job, err := s.modelService.SubmitDownload(ctx, args.Source, args.DestFolder, args.Filename)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to submit download: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Download job submitted:\n- Workflow: %s\n- Source: %s\n- Destination: %s/\n- Status: %s\n\nUse download_status with workflow_name=%q to check progress.",
			job.WorkflowName, job.Source, job.DestFolder, job.Status, job.WorkflowName)), nil
	})
}

type downloadStatusInput struct {
	WorkflowName string `json:"workflow_name" jsonschema:"The Argo Workflow name to check"`
}

func (s *Server) registerDownloadStatus() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "download_status",
		Description: "Check the status of a model download job. Shows whether the download is pending, running, succeeded, or failed.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[downloadStatusInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.WorkflowName == "" {
			return errorResult("workflow_name is required"), nil
		}

		job, err := s.modelService.GetDownloadStatus(ctx, params.Arguments.WorkflowName)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to get download status: %v", err)), nil
		}

		var sb strings.Builder
		fmt.Fprintf(&sb, "Download job: %s\n", job.WorkflowName)
		fmt.Fprintf(&sb, "Status: %s\n", job.Status)
		if job.Source != "" {
			fmt.Fprintf(&sb, "Source: %s\n", job.Source)
		}
		if job.DestFolder != "" {
			fmt.Fprintf(&sb, "Destination: %s/\n", job.DestFolder)
		}
		if job.StartedAt != "" {
			fmt.Fprintf(&sb, "Started: %s\n", job.StartedAt)
		}
		if job.FinishedAt != "" {
			fmt.Fprintf(&sb, "Finished: %s\n", job.FinishedAt)
		}
		if job.Message != "" {
			fmt.Fprintf(&sb, "Message: %s\n", job.Message)
		}

		return textResult(sb.String()), nil
	})
}

// --- Dispatcher tools ---

func (s *Server) registerListEndpoints() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_endpoints",
		Description: "List deployed production workflow endpoints from the dispatcher. These are externally accessible API endpoints for running ComfyUI workflows.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		endpoints, err := s.instanceService.ListEndpoints(ctx, s.dispatcherURL, s.externalAPIURL)
		if err != nil {
			return textResult("No endpoints available (dispatcher may not be running)."), nil
		}

		if len(endpoints) == 0 {
			return textResult("No production endpoints deployed yet."), nil
		}

		var lines []string
		for _, ep := range endpoints {
			lines = append(lines, fmt.Sprintf("- %s: %s", ep.Name, ep.URL))
		}
		return textResult("Production endpoints:\n" + strings.Join(lines, "\n")), nil
	})
}

// --- Dispatcher Pool Tools ---

func (s *Server) registerListPools() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_pools",
		Description: "List production ComfyUI pools managed by the dispatcher. Shows pool name, checkpoints, assigned workflows, replica configuration, GPU tier, and estimated VRAM.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		pools, err := k8s.ListPools(ctx, s.dispatcherURL)
		if err != nil {
			return textResult("No pools available (dispatcher may not be running)."), nil
		}

		if len(pools) == 0 {
			return textResult("No pools configured. The pool policy may be set to \"none\"."), nil
		}

		var lines []string
		lines = append(lines, fmt.Sprintf("Pools (%d):", len(pools)))
		for _, p := range pools {
			lines = append(lines, fmt.Sprintf("- %s", p.Name))
			lines = append(lines, fmt.Sprintf("  Checkpoints: %s", strings.Join(p.Checkpoints, ", ")))
			lines = append(lines, fmt.Sprintf("  Workflows: %s", strings.Join(p.Workflows, ", ")))
			lines = append(lines, fmt.Sprintf("  Replicas: min=%d, max=%d", p.MinReplicas, p.MaxReplicas))
			lines = append(lines, fmt.Sprintf("  GPU tier: %s (est. %d MB VRAM)", p.GPUTier, p.VRAMEstMB))
		}
		return textResult(strings.Join(lines, "\n")), nil
	})
}

func (s *Server) registerPoolAdvisor() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "pool_advisor",
		Description: "Get pool policy recommendations from the dispatcher. Shows the active policy, workflow fingerprints (model dependencies and VRAM estimates), and what each available policy (single, optimized) would produce in terms of pool configuration.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		advisor, err := k8s.GetPoolAdvisor(ctx, s.dispatcherURL)
		if err != nil {
			return textResult("Pool advisor unavailable (dispatcher may not be running)."), nil
		}

		var lines []string
		lines = append(lines, fmt.Sprintf("Active policy: %s", advisor.ActivePolicy))
		lines = append(lines, "")

		if len(advisor.Workflows) > 0 {
			lines = append(lines, "Workflow fingerprints:")
			for _, wf := range advisor.Workflows {
				lines = append(lines, fmt.Sprintf("- %s (checkpoint: %s, est. %d MB VRAM)", wf.Name, wf.Checkpoint, wf.VRAMEstMB))
			}
			lines = append(lines, "")
		}

		for policyName, result := range advisor.Policies {
			lines = append(lines, fmt.Sprintf("Policy \"%s\" → %d pool(s):", policyName, len(result.Pools)))
			for _, p := range result.Pools {
				lines = append(lines, fmt.Sprintf("  - %s: %d workflow(s), GPU tier %s, est. %d MB VRAM",
					p.Name, len(p.Workflows), p.GPUTier, p.VRAMEstMB))
				lines = append(lines, fmt.Sprintf("    Checkpoints: %s", strings.Join(p.Checkpoints, ", ")))
				lines = append(lines, fmt.Sprintf("    Workflows: %s", strings.Join(p.Workflows, ", ")))
			}
			lines = append(lines, "")
		}

		return textResult(strings.Join(lines, "\n")), nil
	})
}

func (s *Server) registerListProductionWorkflows() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_production_workflows",
		Description: "List all production workflows deployed to the dispatcher, including which ones support the OpenAI-compatible image API. Shows native API URLs and OpenAI API availability for each workflow.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[emptyInput]) (*mcp.CallToolResultFor[any], error) {
		endpoints, err := k8s.ListEndpoints(ctx, s.dispatcherURL, s.externalAPIURL)
		if err != nil {
			return textResult("No workflows available (dispatcher may not be running)."), nil
		}

		models, _ := k8s.ListOpenAIModels(ctx, s.dispatcherURL)
		openaiSet := make(map[string]bool)
		for _, m := range models {
			openaiSet[m.ID] = true
		}

		if len(endpoints) == 0 {
			return textResult("No production workflows deployed."), nil
		}

		var lines []string
		lines = append(lines, fmt.Sprintf("Production workflows (%d):", len(endpoints)))
		for _, ep := range endpoints {
			lines = append(lines, fmt.Sprintf("- %s", ep.Name))
			lines = append(lines, fmt.Sprintf("  Native API: POST %s", ep.URL))
			if openaiSet[ep.Name] {
				lines = append(lines, fmt.Sprintf("  OpenAI API: POST %s/v1/images/generations (model=%q)", s.externalAPIURL, ep.Name))
			} else {
				lines = append(lines, "  OpenAI API: not available (no .meta.json)")
			}
		}
		return textResult(strings.Join(lines, "\n")), nil
	})
}

type generateImageInput struct {
	Workflow string                    `json:"workflow" jsonschema:"required,The workflow name to run (e.g. 'example')"`
	Inputs   map[string]map[string]any `json:"inputs" jsonschema:"Node input overrides. Keys are node IDs, values are field overrides. Example: {\"5\": {\"text\": \"a cyberpunk cat\"}}"`
}

func (s *Server) registerGenerateImage() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "generate_image",
		Description: "Generate an image by running a ComfyUI workflow through the dispatcher. Submits a prompt with input overrides and waits for completion. The inputs parameter uses ComfyUI's node override format: {\"nodeID\": {\"field\": value}}. Use list_production_workflows to see available workflows and their node structure. For workflows with OpenAI metadata, the /v1/images/generations endpoint is also available as a simpler alternative.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[generateImageInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.Workflow == "" {
			return errorResult("workflow is required"), nil
		}

		result, err := k8s.GenerateImage(ctx, s.dispatcherURL, params.Arguments.Workflow, params.Arguments.Inputs)
		if err != nil {
			return errorResult(fmt.Sprintf("generation failed: %v", err)), nil
		}

		var lines []string
		lines = append(lines, fmt.Sprintf("Prompt ID: %s", result.PromptID))
		lines = append(lines, fmt.Sprintf("Status: %s", result.Status))

		// Collect output image filenames.
		var imageFilenames []string
		if result.Outputs != nil {
			var outputs map[string]struct {
				Images []struct {
					Filename  string `json:"filename"`
					Subfolder string `json:"subfolder"`
					Type      string `json:"type"`
				} `json:"images"`
			}
			if err := json.Unmarshal(result.Outputs, &outputs); err == nil {
				for _, nodeOutput := range outputs {
					for _, img := range nodeOutput.Images {
						imageFilenames = append(imageFilenames, img.Filename)
						lines = append(lines, fmt.Sprintf("Output: %s", img.Filename))
					}
				}
			}
		}

		// Build response with text + inline images.
		content := []mcp.Content{
			&mcp.TextContent{Text: strings.Join(lines, "\n")},
		}

		// Fetch each output image and include inline.
		for _, filename := range imageFilenames {
			imgData, mimeType, err := k8s.FetchOutput(ctx, s.dispatcherURL, params.Arguments.Workflow, filename)
			if err != nil {
				continue // skip images we can't fetch
			}
			content = append(content, &mcp.ImageContent{
				Data:     []byte(base64.StdEncoding.EncodeToString(imgData)),
				MIMEType: mimeType,
			})
		}

		return &mcp.CallToolResultFor[any]{Content: content}, nil
	})
}

// --- Workflow Deployment Tools ---

type deployWorkflowInput struct {
	WorkflowName string `json:"workflow_name" jsonschema:"required,Name for the workflow (e.g. portrait-v2). Used as filename and API path."`
	WorkflowJSON string `json:"workflow_json" jsonschema:"required,The ComfyUI workflow JSON content in API format."`
	MetadataJSON string `json:"metadata_json,omitempty" jsonschema:"Workflow metadata (.meta.json) as JSON. Needed in practice: without resources.peak_vram_mib the workflow gets no pool. Its openai section also enables the /v1/images endpoints."`
}

func (s *Server) registerDeployWorkflow() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "deploy_workflow",
		Description: "Deploy a ComfyUI workflow to the production dispatcher. Triggers a git bot that commits the workflow JSON (and optional OpenAI metadata) to the repo, pushes to main, and triggers ArgoCD sync. The dispatcher hot-reloads within 1-3 minutes. The workflow_json must be in ComfyUI API format (node IDs as keys). Use deploy_workflow_status to check progress.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[deployWorkflowInput]) (*mcp.CallToolResultFor[any], error) {
		if err := k8s.ValidateName("workflow", params.Arguments.WorkflowName); err != nil {
			return errorResult(err.Error()), nil
		}
		if params.Arguments.WorkflowJSON == "" {
			return errorResult("workflow_json is required"), nil
		}

		// Validate the workflow JSON is valid
		var js json.RawMessage
		if err := json.Unmarshal([]byte(params.Arguments.WorkflowJSON), &js); err != nil {
			return errorResult(fmt.Sprintf("workflow_json is not valid JSON: %v", err)), nil
		}

		// Validate metadata JSON if provided
		if params.Arguments.MetadataJSON != "" {
			if err := json.Unmarshal([]byte(params.Arguments.MetadataJSON), &js); err != nil {
				return errorResult(fmt.Sprintf("metadata_json is not valid JSON: %v", err)), nil
			}
		}

		// Submit the Argo Workflow
		argoParams := map[string]string{
			"workflow-name": params.Arguments.WorkflowName,
			"workflow-json": params.Arguments.WorkflowJSON,
			"metadata-json": params.Arguments.MetadataJSON,
		}
		labels := map[string]string{
			"comfyui.jamandtea.net/type":     "deployment",
			"comfyui.jamandtea.net/workflow": params.Arguments.WorkflowName,
		}

		workflowID, err := s.trainingService.Client().SubmitFromTemplate(ctx, "deploy-workflow", argoParams, labels)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to submit deploy workflow: %v", err)), nil
		}

		var lines []string
		lines = append(lines, "Workflow deployment started.")
		lines = append(lines, fmt.Sprintf("Argo Workflow: %s", workflowID))
		lines = append(lines, fmt.Sprintf("Deploying: %s", params.Arguments.WorkflowName))
		if params.Arguments.MetadataJSON != "" {
			lines = append(lines, "OpenAI metadata: included")
		}
		lines = append(lines, "")
		lines = append(lines, "Use deploy_workflow_status to check progress.")
		lines = append(lines, "The workflow will be available via the dispatcher within 1-3 minutes after completion.")
		return textResult(strings.Join(lines, "\n")), nil
	})
}

type deployStatusInput struct {
	WorkflowName string `json:"workflow_name" jsonschema:"required,The Argo Workflow name returned by deploy_workflow."`
}

func (s *Server) registerDeployWorkflowStatus() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "deploy_workflow_status",
		Description: "Check the status of a workflow deployment. Pass the Argo Workflow name returned by deploy_workflow.",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.CallToolParamsFor[deployStatusInput]) (*mcp.CallToolResultFor[any], error) {
		if params.Arguments.WorkflowName == "" {
			return errorResult("workflow_name is required"), nil
		}

		status, err := s.trainingService.Client().GetStatus(ctx, params.Arguments.WorkflowName)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to get workflow status: %v", err)), nil
		}

		var lines []string
		lines = append(lines, fmt.Sprintf("Workflow: %s", status.Name))
		lines = append(lines, fmt.Sprintf("Phase: %s", status.Phase))
		if status.StartedAt != "" {
			lines = append(lines, fmt.Sprintf("Started: %s", status.StartedAt))
		}
		if status.FinishedAt != "" {
			lines = append(lines, fmt.Sprintf("Finished: %s", status.FinishedAt))
		}
		if status.Message != "" {
			lines = append(lines, fmt.Sprintf("Message: %s", status.Message))
		}

		if len(status.Nodes) > 0 {
			lines = append(lines, "")
			lines = append(lines, "Steps:")
			for _, node := range status.Nodes {
				if node.DisplayName != "" {
					lines = append(lines, fmt.Sprintf("  - %s: %s", node.DisplayName, node.Phase))
				}
			}
		}

		return textResult(strings.Join(lines, "\n")), nil
	})
}

// --- Helpers ---

func textResult(text string) *mcp.CallToolResultFor[any] {
	return &mcp.CallToolResultFor[any]{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}
}

func errorResult(msg string) *mcp.CallToolResultFor[any] {
	return &mcp.CallToolResultFor[any]{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "Error: " + msg},
		},
		IsError: true,
	}
}
