// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/mlflow"
	s3client "github.com/jamandtea-preserves/tcluster-art/platform-service/internal/s3"
)

// LoRA represents a trained LoRA model with full details.
type LoRA struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	TriggerWord    string         `json:"trigger_word"`
	BaseModel      string         `json:"base_model"`
	TrainingType   string         `json:"training_type"`
	DatasetID      string         `json:"dataset_id"`
	ArgoWorkflow   string         `json:"argo_workflow"`
	MlflowRunID    string         `json:"mlflow_run_id,omitempty"`
	MlflowRunURL   string         `json:"mlflow_run_url,omitempty"`
	FilePath       string         `json:"file_path"`
	FileSizeMB     float64        `json:"file_size_mb"`
	LoRAHash       string         `json:"lora_hash,omitempty"`
	CreatedAt      string         `json:"created_at"`
	Status         string         `json:"status"`
	Version        string         `json:"version,omitempty"`
	Stage          string         `json:"stage,omitempty"`
	SampleImages   []string       `json:"sample_images,omitempty"`
	TrainingParams map[string]any `json:"training_params,omitempty"`
	Metrics        map[string]any `json:"metrics,omitempty"`
}

// LoRASummary is a brief view of a LoRA for list operations.
type LoRASummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	TriggerWord string `json:"trigger_word"`
	BaseModel   string `json:"base_model"`
	Status      string `json:"status"`
	Stage       string `json:"stage,omitempty"`
	Version     string `json:"version,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// LoRAService provides business logic for LoRA registry operations.
// Reads from MLflow model registry (primary) with S3 for presigned downloads.
type LoRAService struct {
	mlflowClient *mlflow.Client
	s3Client     *s3client.Client
	mlflowUIURL  string
}

// NewLoRAService creates a new LoRAService.
func NewLoRAService(mlflowClient *mlflow.Client, s3Client *s3client.Client, mlflowUIURL string) *LoRAService {
	return &LoRAService{
		mlflowClient: mlflowClient,
		s3Client:     s3Client,
		mlflowUIURL:  mlflowUIURL,
	}
}

// List returns summaries of all registered LoRAs from the MLflow model registry.
func (s *LoRAService) List(ctx context.Context) ([]LoRASummary, error) {
	if s.mlflowClient == nil || !s.mlflowClient.Available() {
		return nil, fmt.Errorf("MLflow client not configured")
	}

	models, err := s.mlflowClient.SearchRegisteredModels(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("listing registered models: %w", err)
	}

	var summaries []LoRASummary
	for _, model := range models {
		summary := LoRASummary{
			ID:          model.Name, // Use model name as ID
			Name:        model.Name,
			TriggerWord: model.Tags["trigger_word"],
			BaseModel:   model.Tags["base_model"],
			Status:      "registered",
		}
		if model.CreationTimestamp > 0 {
			summary.CreatedAt = time.UnixMilli(model.CreationTimestamp).UTC().Format(time.RFC3339)
		}
		// Get stage from latest version
		if len(model.LatestVersions) > 0 {
			latest := model.LatestVersions[0]
			summary.Version = latest.Version
			summary.Stage = latest.CurrentStage
		}
		summaries = append(summaries, summary)
	}

	return summaries, nil
}

// Get returns full details of a registered LoRA by name from MLflow.
func (s *LoRAService) Get(ctx context.Context, name string) (*LoRA, error) {
	if s.mlflowClient == nil || !s.mlflowClient.Available() {
		return nil, fmt.Errorf("MLflow client not configured")
	}

	models, err := s.mlflowClient.SearchRegisteredModels(ctx, fmt.Sprintf("name='%s'", name))
	if err != nil {
		return nil, fmt.Errorf("getting registered model %s: %w", name, err)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("LoRA %s not found", name)
	}
	model := models[0]

	lora := &LoRA{
		ID:          model.Name,
		Name:        model.Name,
		TriggerWord: model.Tags["trigger_word"],
		BaseModel:   model.Tags["base_model"],
		Status:      "registered",
		FilePath:    fmt.Sprintf("/models/loras/%s.safetensors", model.Name),
	}
	if model.CreationTimestamp > 0 {
		lora.CreatedAt = time.UnixMilli(model.CreationTimestamp).UTC().Format(time.RFC3339)
	}

	// Get details from the latest model version
	if len(model.LatestVersions) > 0 {
		latest := model.LatestVersions[0]
		lora.Version = latest.Version
		lora.Stage = latest.CurrentStage
		lora.MlflowRunID = latest.RunID
		lora.LoRAHash = latest.Tags["lora_hash"]

		if latest.RunID != "" {
			// Build MLflow run URL
			lora.MlflowRunURL = s.buildMLflowRunURL(latest.RunID)

			// Fetch the linked run for training params and metrics
			run, err := s.mlflowClient.GetRun(ctx, latest.RunID)
			if err == nil {
				lora.TrainingType = run.Tags["training_type"]
				if lora.TrainingType == "" {
					lora.TrainingType = run.Params["training_type"]
				}
				lora.DatasetID = run.Tags["dataset_id"]
				lora.ArgoWorkflow = run.Tags["argo_workflow_name"]
				if lora.TriggerWord == "" {
					lora.TriggerWord = run.Params["trigger_word"]
				}
				if lora.BaseModel == "" {
					lora.BaseModel = run.Tags["base_model"]
				}

				// Training params
				lora.TrainingParams = make(map[string]any)
				for k, v := range run.Params {
					lora.TrainingParams[k] = v
				}

				// Latest metrics (non-system)
				lora.Metrics = make(map[string]any)
				for k, v := range run.LatestMetrics {
					if k == "loss" || k == "lr" || k == "learning_rate" {
						lora.Metrics[k] = v.Value
					}
				}
			}
		}
	}

	// Generate presigned download URL for the final safetensors
	downloadKey := fmt.Sprintf("outputs/%s/final/%s.safetensors", model.Name, model.Name)
	if downloadURL, err := s.s3Client.PresignGet(ctx, downloadKey, 1*time.Hour); err == nil {
		lora.SampleImages = []string{} // Clear — samples now come from MLflow artifacts
		// Store the download URL in FilePath for now (the UI can use it)
		_ = downloadURL // TODO: expose as a dedicated download_url field
	}

	return lora, nil
}

// Promote copies a checkpoint safetensors from S3 to EFS for use in ComfyUI.
// s3Key is the full S3 key to the safetensors file. loraName is the name
// to use on EFS (e.g., "my-style-step-750").
func (s *LoRAService) Promote(ctx context.Context, s3Key, loraName, efsRoot string) (string, error) {
	if err := ValidateCheckpointKey(s3Key); err != nil {
		return "", err
	}
	if err := ValidateModelFileName(loraName); err != nil {
		return "", err
	}
	efsPath := fmt.Sprintf("%s/loras/%s.safetensors", efsRoot, loraName)

	// Ensure the directory exists
	lorasDir := fmt.Sprintf("%s/loras", efsRoot)
	if err := os.MkdirAll(lorasDir, 0o755); err != nil {
		return "", fmt.Errorf("creating loras directory: %w", err)
	}

	if err := s.s3Client.DownloadFile(ctx, s3Key, efsPath); err != nil {
		return "", fmt.Errorf("downloading checkpoint to EFS: %w", err)
	}

	return efsPath, nil
}

func (s *LoRAService) buildMLflowRunURL(runID string) string {
	base := s.mlflowUIURL
	if base == "" && s.mlflowClient != nil {
		base = s.mlflowClient.BaseURL()
	}
	if base == "" || runID == "" {
		return ""
	}
	// We don't know the experiment ID here, so link to the run search
	return fmt.Sprintf("%s/#/experiments/runs/%s", base, runID)
}
