// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/argo"
)

// BaseModel represents an available base model checkpoint.
type BaseModel struct {
	Name     string `json:"name"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
}

// ModelFile represents a single model file with its metadata.
type ModelFile struct {
	Name   string  `json:"name"`
	Path   string  `json:"path"`
	SizeMB float64 `json:"size_mb"`
}

// ModelFolder represents a folder of model files (e.g., checkpoints, loras).
type ModelFolder struct {
	Folder string      `json:"folder"`
	Files  []ModelFile `json:"files"`
}

// DownloadJob represents a model download job with full status details.
type DownloadJob struct {
	WorkflowName string `json:"workflow_name"`
	Source       string `json:"source"`
	DestFolder   string `json:"dest_folder"`
	Filename     string `json:"filename,omitempty"`
	Status       string `json:"status"`
	StartedAt    string `json:"started_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	Message      string `json:"message,omitempty"`
}

// DownloadJobSummary is a brief view of a model download job.
type DownloadJobSummary struct {
	WorkflowName string `json:"workflow_name"`
	Source       string `json:"source"`
	DestFolder   string `json:"dest_folder"`
	Status       string `json:"status"`
	StartedAt    string `json:"started_at,omitempty"`
}

// validModelFolders lists the allowed model subdirectories.
var validModelFolders = map[string]bool{
	"checkpoints":      true,
	"loras":            true,
	"vae":              true,
	"controlnet":       true,
	"clip":             true,
	"upscale_models":   true,
	"embeddings":       true,
	"text_encoders":    true,
	"diffusion_models": true,
}

// ModelService provides business logic for listing available base models.
type ModelService struct {
	modelsDir  string       // /models/checkpoints (for ListBaseModels)
	modelsRoot string       // /models (EFS root, for ListAllModels)
	argoClient *argo.Client // for download submission
}

// NewModelService creates a new ModelService that reads from the given directory.
// modelsDir should be the path to the EFS-mounted checkpoints directory
// (e.g., /models/checkpoints).
// modelsRoot should be the EFS root (e.g., /models).
func NewModelService(modelsDir, modelsRoot string, argoClient *argo.Client) *ModelService {
	return &ModelService{
		modelsDir:  modelsDir,
		modelsRoot: modelsRoot,
		argoClient: argoClient,
	}
}

// ModelsRoot returns the EFS root path (e.g., /models).
func (s *ModelService) ModelsRoot() string { return s.modelsRoot }

// hubModels are base models hosted on HuggingFace Hub that ai-toolkit can
// download at runtime.  They don't live on EFS so we add them statically.
var hubModels = []BaseModel{
	{Name: "Qwen/Qwen-Image-2512", Filename: "Qwen/Qwen-Image-2512", Path: "Qwen/Qwen-Image-2512"},
}

// ListBaseModels scans the checkpoints directory and returns available base models.
// It looks for .safetensors and .ckpt files, and appends any hub-hosted models.
func (s *ModelService) ListBaseModels(ctx context.Context) ([]BaseModel, error) {
	slog.Debug("listing base models", "dir", s.modelsDir)
	entries, err := os.ReadDir(s.modelsDir)
	if err != nil {
		slog.Error("failed to read models directory", "dir", s.modelsDir, "error", err)
		// If the directory doesn't exist, return an empty list rather than an error.
		// This allows the service to run in environments without EFS mounted.
		if os.IsNotExist(err) {
			return append([]BaseModel{}, hubModels...), nil
		}
		return nil, err
	}
	slog.Debug("found entries in models directory", "dir", s.modelsDir, "count", len(entries))

	var models []BaseModel
	for _, entry := range entries {
		if entry.IsDir() {
			// Check for models inside subdirectories (e.g., checkpoints/FLUX.1-dev/)
			subDir := s.modelsDir + "/" + entry.Name()
			subEntries, err := os.ReadDir(subDir)
			if err != nil {
				continue
			}
			for _, subEntry := range subEntries {
				if isModelFile(subEntry.Name()) {
					models = append(models, BaseModel{
						Name:     entry.Name() + "/" + stripModelExtension(subEntry.Name()),
						Filename: subEntry.Name(),
						Path:     entry.Name() + "/" + subEntry.Name(),
					})
				}
			}
			continue
		}

		if isModelFile(entry.Name()) {
			models = append(models, BaseModel{
				Name:     stripModelExtension(entry.Name()),
				Filename: entry.Name(),
				Path:     entry.Name(),
			})
		}
	}

	// Append hub-hosted models that aren't on EFS.
	models = append(models, hubModels...)

	return models, nil
}

// isModelFile returns true if the filename has a model file extension.
func isModelFile(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".safetensors") ||
		strings.HasSuffix(lower, ".ckpt") ||
		strings.HasSuffix(lower, ".pt") ||
		strings.HasSuffix(lower, ".pth") ||
		strings.HasSuffix(lower, ".bin")
}

// stripModelExtension removes the model file extension from a filename.
func stripModelExtension(name string) string {
	for _, ext := range []string{".safetensors", ".ckpt", ".pt", ".pth", ".bin"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// ListAllModels scans the modelsRoot directory for all model files grouped by folder.
func (s *ModelService) ListAllModels(ctx context.Context) ([]ModelFolder, error) {
	slog.Debug("listing all models", "root", s.modelsRoot)

	folders := []string{"checkpoints", "loras", "vae", "controlnet", "clip", "upscale_models", "embeddings", "text_encoders", "diffusion_models"}
	var result []ModelFolder

	for _, folder := range folders {
		folderPath := filepath.Join(s.modelsRoot, folder)
		var files []ModelFile

		err := filepath.Walk(folderPath, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				// Skip inaccessible paths
				return nil
			}
			if info.IsDir() {
				return nil
			}
			if !isModelFile(info.Name()) {
				return nil
			}

			relPath, err := filepath.Rel(folderPath, path)
			if err != nil {
				relPath = info.Name()
			}

			sizeMB := float64(info.Size()) / (1024 * 1024)
			files = append(files, ModelFile{
				Name:   info.Name(),
				Path:   relPath,
				SizeMB: float64(int(sizeMB*100)) / 100, // round to 2 decimal places
			})
			return nil
		})
		if err != nil {
			// If the directory doesn't exist, just skip it
			if os.IsNotExist(err) {
				continue
			}
			slog.Warn("error scanning model folder", "folder", folder, "error", err)
		}

		result = append(result, ModelFolder{
			Folder: folder,
			Files:  files,
		})
	}

	return result, nil
}

// SubmitDownload submits a model download workflow via Argo.
func (s *ModelService) SubmitDownload(ctx context.Context, source, destFolder, filename string) (*DownloadJob, error) {
	if !validModelFolders[destFolder] {
		return nil, fmt.Errorf("invalid dest_folder: %s (valid: checkpoints, loras, vae, controlnet, clip, upscale_models, embeddings, text_encoders, diffusion_models)", destFolder)
	}

	if source == "" {
		return nil, fmt.Errorf("source is required")
	}

	params := map[string]string{
		"source":      source,
		"dest-folder": destFolder,
	}
	if filename != "" {
		if err := ValidateModelFileName(filename); err != nil {
			return nil, err
		}
		params["filename"] = filename
	}

	labels := map[string]string{
		"comfyui.jamandtea.net/job-type":    "model-download",
		"comfyui.jamandtea.net/dest-folder": destFolder,
		"comfyui.jamandtea.net/source":      sanitizeLabel(source),
	}

	workflowName, err := s.argoClient.SubmitFromTemplate(ctx, "model-download", params, labels)
	if err != nil {
		return nil, fmt.Errorf("submitting download workflow: %w", err)
	}

	return &DownloadJob{
		WorkflowName: workflowName,
		Source:       source,
		DestFolder:   destFolder,
		Filename:     filename,
		Status:       "Pending",
	}, nil
}

// GetDownloadStatus returns the status of a model download job.
func (s *ModelService) GetDownloadStatus(ctx context.Context, workflowName string) (*DownloadJob, error) {
	status, err := s.argoClient.GetStatus(ctx, workflowName)
	if err != nil {
		return nil, fmt.Errorf("getting download job %s: %w", workflowName, err)
	}

	// Get labels from the workflow to extract source and dest-folder
	wfList, err := s.argoClient.List(ctx, fmt.Sprintf("metadata.name=%s", workflowName))
	var source, destFolder string
	if err == nil {
		for _, wf := range wfList {
			if wf.Name == workflowName {
				source = wf.Labels["comfyui.jamandtea.net/source"]
				destFolder = wf.Labels["comfyui.jamandtea.net/dest-folder"]
				break
			}
		}
	}

	return &DownloadJob{
		WorkflowName: status.Name,
		Source:       source,
		DestFolder:   destFolder,
		Status:       status.Phase,
		StartedAt:    status.StartedAt,
		FinishedAt:   status.FinishedAt,
		Message:      status.Message,
	}, nil
}

// ListDownloads returns summaries of all model download jobs.
func (s *ModelService) ListDownloads(ctx context.Context) ([]DownloadJobSummary, error) {
	workflows, err := s.argoClient.List(ctx, "comfyui.jamandtea.net/job-type=model-download")
	if err != nil {
		return nil, fmt.Errorf("listing download jobs: %w", err)
	}

	var summaries []DownloadJobSummary
	for _, wf := range workflows {
		summaries = append(summaries, DownloadJobSummary{
			WorkflowName: wf.Name,
			Source:       wf.Labels["comfyui.jamandtea.net/source"],
			DestFolder:   wf.Labels["comfyui.jamandtea.net/dest-folder"],
			Status:       wf.Phase,
			StartedAt:    wf.StartedAt,
		})
	}

	return summaries, nil
}

// CancelDownload cancels a running model download job.
func (s *ModelService) CancelDownload(ctx context.Context, workflowName string) error {
	if err := s.argoClient.Cancel(ctx, workflowName); err != nil {
		return fmt.Errorf("canceling download job %s: %w", workflowName, err)
	}
	return nil
}

// sanitizeLabel makes a string safe for use as a Kubernetes label value.
// K8s labels must be alphanumeric, '-', '_', or '.', max 63 chars,
// and must start and end with an alphanumeric character.
func sanitizeLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
		if b.Len() >= 63 {
			break
		}
	}
	result := b.String()
	// Trim leading/trailing non-alphanumeric characters (K8s label requirement)
	result = strings.TrimLeftFunc(result, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	})
	result = strings.TrimRightFunc(result, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	})
	return result
}
