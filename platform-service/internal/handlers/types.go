// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handlers

// --- Workspace types ---

type WorkspaceResponse struct {
	Name        string `json:"name"`
	Created     string `json:"created"`
	HasInstance bool   `json:"hasInstance"`
}

type CreateWorkspaceRequest struct {
	Name string `json:"name"`
}

// --- Instance types ---

type InstanceResponse struct {
	Workspace string `json:"workspace"`
	Status    string `json:"status"`
	URL       string `json:"url,omitempty"`
}

// --- Endpoint types ---

type EndpointResponse struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// --- Pool types ---

type PoolStatusResponse struct {
	Name          string   `json:"name"`
	Workflows     []string `json:"workflows"`
	MinReplicas   int32    `json:"min_replicas"`
	MaxReplicas   int32    `json:"max_replicas"`
	ReadyReplicas int32    `json:"ready_replicas"`
	Status        string   `json:"status"` // "ready", "scaling", "offline"
	GPUTier       string   `json:"gpu_tier"`
	VRAMEstMB     int      `json:"estimated_vram_mb"`
}

// --- GPU types ---

type GPUNodeSummaryResponse struct {
	Total int `json:"total"`
	Ready int `json:"ready"`
}

// --- Dataset types ---

type CreateDatasetRequest struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	TriggerWord string `json:"trigger_word"`
}

type DatasetResponse struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Type        string                 `json:"type"`
	TriggerWord string                 `json:"trigger_word"`
	Status      string                 `json:"status"`
	ImageCount  int                    `json:"image_count"`
	CreatedAt   string                 `json:"created_at"`
	Images      []DatasetImageResponse `json:"images,omitempty"`
}

type DatasetImageResponse struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	Caption string `json:"caption,omitempty"`
}

type DatasetSummaryResponse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	TriggerWord string `json:"trigger_word"`
	Status      string `json:"status"`
	ImageCount  int    `json:"image_count"`
	CreatedAt   string `json:"created_at"`
}

type GenerateUploadURLsRequest struct {
	Filenames []string `json:"filenames"`
}

type PresignedURLResponse struct {
	Filename string `json:"filename"`
	URL      string `json:"url"`
}

type UpdateCaptionRequest struct {
	Caption string `json:"caption"`
}

// --- Training types ---

type SubmitTrainingRequest struct {
	DatasetID    string                 `json:"dataset_id"`
	BaseModel    string                 `json:"base_model"`
	Preset       string                 `json:"preset"`
	LoRAName     string                 `json:"lora_name"`
	TriggerWord  string                 `json:"trigger_word"`
	SkipCaption  bool                   `json:"skip_caption"`
	CustomParams *TrainingParamsRequest `json:"custom_params,omitempty"`
	// NumGPUs selects the DDP world size (1, 2, 4, or 8). Unset/zero
	// defaults to 1 at the service layer for back-compat; the UI always
	// sends an explicit value.
	NumGPUs int `json:"num_gpus,omitempty"`
}

type TrainingParamsRequest struct {
	Steps              int    `json:"steps"`
	LearningRate       string `json:"learning_rate"`
	LoRArank           int    `json:"lora_rank"`
	Resolution         int    `json:"resolution"`
	SampleInterval     int    `json:"sample_interval,omitempty"`
	SamplePrompts      string `json:"sample_prompts,omitempty"`
	CheckpointingSteps int    `json:"checkpointing_steps,omitempty"`
}

type TrainingJobResponse struct {
	WorkflowName string                 `json:"workflow_name"`
	DatasetID    string                 `json:"dataset_id,omitempty"`
	LoRAName     string                 `json:"lora_name,omitempty"`
	BaseModel    string                 `json:"base_model,omitempty"`
	Preset       string                 `json:"preset,omitempty"`
	NumGPUs      int                    `json:"num_gpus,omitempty"`
	Status       string                 `json:"status"`
	StartedAt    string                 `json:"started_at,omitempty"`
	FinishedAt   string                 `json:"finished_at,omitempty"`
	Message      string                 `json:"message,omitempty"`
	Steps        []TrainingStepResponse `json:"steps,omitempty"`
	MLflowRunID  string                 `json:"mlflow_run_id,omitempty"`
	MLflowRunURL string                 `json:"mlflow_run_url,omitempty"`
}

type TrainingStepResponse struct {
	Name  string `json:"name"`
	Phase string `json:"phase"`
}

type TrainingJobSummaryResponse struct {
	WorkflowName string `json:"workflow_name"`
	DatasetID    string `json:"dataset_id,omitempty"`
	LoRAName     string `json:"lora_name,omitempty"`
	BaseModel    string `json:"base_model,omitempty"`
	Status       string `json:"status"`
	StartedAt    string `json:"started_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	MLflowRunID  string `json:"mlflow_run_id,omitempty"`
	MLflowRunURL string `json:"mlflow_run_url,omitempty"`
}

// --- LoRA types ---

type LoRAResponse struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	TriggerWord    string         `json:"trigger_word"`
	BaseModel      string         `json:"base_model"`
	TrainingType   string         `json:"training_type,omitempty"`
	DatasetID      string         `json:"dataset_id,omitempty"`
	ArgoWorkflow   string         `json:"argo_workflow,omitempty"`
	MlflowRunID    string         `json:"mlflow_run_id,omitempty"`
	MlflowRunURL   string         `json:"mlflow_run_url,omitempty"`
	FilePath       string         `json:"file_path,omitempty"`
	FileSizeMB     float64        `json:"file_size_mb,omitempty"`
	LoRAHash       string         `json:"lora_hash,omitempty"`
	CreatedAt      string         `json:"created_at"`
	Status         string         `json:"status"`
	Version        string         `json:"version,omitempty"`
	Stage          string         `json:"stage,omitempty"`
	SampleImages   []string       `json:"sample_images,omitempty"`
	TrainingParams map[string]any `json:"training_params,omitempty"`
	Metrics        map[string]any `json:"metrics,omitempty"`
}

type LoRASummaryResponse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	TriggerWord string `json:"trigger_word"`
	BaseModel   string `json:"base_model"`
	Status      string `json:"status"`
	Stage       string `json:"stage,omitempty"`
	Version     string `json:"version,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// --- Model types ---

type BaseModelResponse struct {
	Name     string `json:"name"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
}

type ModelFileResponse struct {
	Name   string  `json:"name"`
	Path   string  `json:"path"`
	SizeMB float64 `json:"size_mb"`
}

type ModelFolderResponse struct {
	Folder string              `json:"folder"`
	Files  []ModelFileResponse `json:"files"`
}

type DownloadModelRequest struct {
	Source     string `json:"source"`
	DestFolder string `json:"dest_folder"`
	Filename   string `json:"filename,omitempty"`
}

type DownloadJobResponse struct {
	WorkflowName string `json:"workflow_name"`
	Source       string `json:"source"`
	DestFolder   string `json:"dest_folder"`
	Status       string `json:"status"`
	StartedAt    string `json:"started_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	Message      string `json:"message,omitempty"`
}

// --- Error type ---

type ErrorResponse struct {
	Error string `json:"error"`
}
