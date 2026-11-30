// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/argo"
	s3client "github.com/jamandtea-preserves/tcluster-art/platform-service/internal/s3"
)

const (
	maxImagesPerDataset = 500
	uploadURLExpiry     = 15 * time.Minute
	previewURLExpiry    = 1 * time.Hour
)

// Dataset represents a training dataset with full metadata.
type Dataset struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Type        string         `json:"type"`
	TriggerWord string         `json:"trigger_word"`
	Status      string         `json:"status"`
	ImageCount  int            `json:"image_count"`
	CreatedAt   string         `json:"created_at"`
	Images      []DatasetImage `json:"images,omitempty"`
}

// DatasetSummary is a brief view of a dataset for list operations.
type DatasetSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	TriggerWord string `json:"trigger_word"`
	Status      string `json:"status"`
	ImageCount  int    `json:"image_count"`
	CreatedAt   string `json:"created_at"`
}

// DatasetImage represents an image within a dataset.
type DatasetImage struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	Caption string `json:"caption,omitempty"`
}

// PresignedURL represents a presigned URL for uploading a file.
type PresignedURL struct {
	Filename string `json:"filename"`
	URL      string `json:"url"`
}

// datasetMetadata is the structure stored in S3 as metadata.json.
type datasetMetadata struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	TriggerWord string `json:"trigger_word"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at"`
}

// DatasetService provides business logic for training dataset management.
type DatasetService struct {
	s3Client   *s3client.Client
	argoClient *argo.Client
}

// NewDatasetService creates a new DatasetService.
func NewDatasetService(s3Client *s3client.Client, argoClient *argo.Client) *DatasetService {
	return &DatasetService{s3Client: s3Client, argoClient: argoClient}
}

// Create creates a new dataset with the given name, type, and trigger word.
// The dataset is stored as metadata.json in S3 at datasets/{id}/.
func (s *DatasetService) Create(ctx context.Context, name, datasetType, triggerWord string) (*Dataset, error) {
	id := uuid.New().String()
	now := time.Now().UTC().Format(time.RFC3339)

	meta := datasetMetadata{
		ID:          id,
		Name:        name,
		Type:        datasetType,
		TriggerWord: triggerWord,
		Status:      "created",
		CreatedAt:   now,
	}

	key := fmt.Sprintf("datasets/%s/metadata.json", id)
	if err := s.s3Client.PutJSON(ctx, key, meta); err != nil {
		return nil, fmt.Errorf("writing dataset metadata: %w", err)
	}

	return &Dataset{
		ID:          id,
		Name:        name,
		Type:        datasetType,
		TriggerWord: triggerWord,
		Status:      "created",
		ImageCount:  0,
		CreatedAt:   now,
	}, nil
}

// List returns summaries of all datasets.
func (s *DatasetService) List(ctx context.Context) ([]DatasetSummary, error) {
	// List all metadata.json files under datasets/
	objects, err := s.s3Client.ListObjects(ctx, "datasets/")
	if err != nil {
		return nil, fmt.Errorf("listing datasets: %w", err)
	}

	// Group objects by dataset ID to count images
	datasetIDs := make(map[string]bool)
	imageCounts := make(map[string]int)

	for _, obj := range objects {
		parts := strings.SplitN(strings.TrimPrefix(obj.Key, "datasets/"), "/", 2)
		if len(parts) < 2 {
			continue
		}
		datasetID := parts[0]
		rest := parts[1]

		if rest == "metadata.json" {
			datasetIDs[datasetID] = true
		}
		if strings.HasPrefix(rest, "images/") && rest != "images/" {
			imageCounts[datasetID]++
		}
	}

	var summaries []DatasetSummary
	for id := range datasetIDs {
		var meta datasetMetadata
		metaKey := fmt.Sprintf("datasets/%s/metadata.json", id)
		if err := s.s3Client.GetJSON(ctx, metaKey, &meta); err != nil {
			continue // Skip datasets with unreadable metadata
		}

		summaries = append(summaries, DatasetSummary{
			ID:          meta.ID,
			Name:        meta.Name,
			Type:        meta.Type,
			TriggerWord: meta.TriggerWord,
			Status:      meta.Status,
			ImageCount:  imageCounts[id],
			CreatedAt:   meta.CreatedAt,
		})
	}

	return summaries, nil
}

// Get returns a dataset with its images and captions.
func (s *DatasetService) Get(ctx context.Context, id string) (*Dataset, error) {
	var meta datasetMetadata
	metaKey := fmt.Sprintf("datasets/%s/metadata.json", id)
	if err := s.s3Client.GetJSON(ctx, metaKey, &meta); err != nil {
		return nil, fmt.Errorf("getting dataset %s: %w", id, err)
	}

	// List images
	imagePrefix := fmt.Sprintf("datasets/%s/images/", id)
	imageObjects, err := s.s3Client.ListObjects(ctx, imagePrefix)
	if err != nil {
		return nil, fmt.Errorf("listing images for dataset %s: %w", id, err)
	}

	// List captions
	captionPrefix := fmt.Sprintf("datasets/%s/captions/", id)
	captionObjects, err := s.s3Client.ListObjects(ctx, captionPrefix)
	if err != nil {
		return nil, fmt.Errorf("listing captions for dataset %s: %w", id, err)
	}

	// Build a map of caption filenames -> we'll match them to images
	captionSet := make(map[string]bool)
	for _, obj := range captionObjects {
		basename := path.Base(obj.Key)
		captionSet[basename] = true
	}

	var images []DatasetImage
	for _, obj := range imageObjects {
		imageName := path.Base(obj.Key)
		if imageName == "" {
			continue
		}

		image := DatasetImage{Name: imageName}

		// Generate presigned GET URL for image preview
		imageKey := fmt.Sprintf("datasets/%s/images/%s", id, imageName)
		if previewURL, err := s.s3Client.PresignGet(ctx, imageKey, previewURLExpiry); err == nil {
			image.URL = previewURL
		}

		// Check if a caption .txt file exists for this image
		captionFile := strings.TrimSuffix(imageName, path.Ext(imageName)) + ".txt"
		if captionSet[captionFile] {
			// Read the caption content (plain text, not JSON)
			captionKey := fmt.Sprintf("datasets/%s/captions/%s", id, captionFile)
			if caption, err := s.s3Client.GetText(ctx, captionKey); err == nil {
				image.Caption = caption
			}
		}

		images = append(images, image)
	}

	return &Dataset{
		ID:          meta.ID,
		Name:        meta.Name,
		Type:        meta.Type,
		TriggerWord: meta.TriggerWord,
		Status:      meta.Status,
		ImageCount:  len(images),
		CreatedAt:   meta.CreatedAt,
		Images:      images,
	}, nil
}

// Delete removes a dataset and all its associated files from S3.
func (s *DatasetService) Delete(ctx context.Context, id string) error {
	prefix := fmt.Sprintf("datasets/%s/", id)
	if err := s.s3Client.DeletePrefix(ctx, prefix); err != nil {
		return fmt.Errorf("deleting dataset %s: %w", id, err)
	}
	return nil
}

// GenerateUploadURLs generates presigned PUT URLs for uploading images to a dataset.
// Enforces a maximum of 500 images per dataset.
func (s *DatasetService) GenerateUploadURLs(ctx context.Context, datasetID string, filenames []string) ([]PresignedURL, error) {
	// Check current image count
	imagePrefix := fmt.Sprintf("datasets/%s/images/", datasetID)
	existingImages, err := s.s3Client.ListObjects(ctx, imagePrefix)
	if err != nil {
		return nil, fmt.Errorf("counting existing images: %w", err)
	}

	currentCount := len(existingImages)
	if currentCount+len(filenames) > maxImagesPerDataset {
		return nil, fmt.Errorf("upload would exceed the %d image limit (currently %d images, attempting to add %d)",
			maxImagesPerDataset, currentCount, len(filenames))
	}

	var urls []PresignedURL
	for _, filename := range filenames {
		key := fmt.Sprintf("datasets/%s/images/%s", datasetID, filename)
		contentType := inferContentType(filename)

		url, err := s.s3Client.PresignPut(ctx, key, contentType, uploadURLExpiry)
		if err != nil {
			return nil, fmt.Errorf("generating upload URL for %s: %w", filename, err)
		}

		urls = append(urls, PresignedURL{
			Filename: filename,
			URL:      url,
		})
	}

	return urls, nil
}

// TriggerCaptioning submits a caption-only workflow for the dataset.
// This is a convenience that creates an Argo workflow with skip-training=true.
// Returns the workflow name. Note: actual submission is done by the training service;
// this method just updates the dataset status and returns an indicator.
func (s *DatasetService) TriggerCaptioning(ctx context.Context, datasetID string) (string, error) {
	// Read dataset metadata to get type and trigger word
	var meta datasetMetadata
	metaKey := fmt.Sprintf("datasets/%s/metadata.json", datasetID)
	if err := s.s3Client.GetJSON(ctx, metaKey, &meta); err != nil {
		return "", fmt.Errorf("reading dataset metadata: %w", err)
	}

	// Update status to captioning
	meta.Status = "captioning"
	if err := s.s3Client.PutJSON(ctx, metaKey, meta); err != nil {
		return "", fmt.Errorf("updating dataset status: %w", err)
	}

	// Submit captioning Argo Workflow using the dedicated caption template
	params := map[string]string{
		"dataset-id":    datasetID,
		"trigger-word":  meta.TriggerWord,
		"training-type": meta.Type,
	}
	labels := map[string]string{
		"comfyui.jamandtea.net/job-type": "captioning",
		"comfyui.jamandtea.net/dataset":  datasetID,
	}

	workflowName, err := s.argoClient.SubmitFromTemplate(ctx, "dataset-caption", params, labels)
	if err != nil {
		return "", fmt.Errorf("submitting captioning workflow: %w", err)
	}

	return workflowName, nil
}

// UpdateCaption updates the caption for a specific image in a dataset.
func (s *DatasetService) UpdateCaption(ctx context.Context, datasetID, imageName, caption string) error {
	// Write caption as a plain text file
	captionFile := strings.TrimSuffix(imageName, path.Ext(imageName)) + ".txt"
	captionKey := fmt.Sprintf("datasets/%s/captions/%s", datasetID, captionFile)

	if err := s.s3Client.PutJSON(ctx, captionKey, caption); err != nil {
		return fmt.Errorf("updating caption for %s: %w", imageName, err)
	}

	return nil
}

// inferContentType returns a MIME type based on file extension.
func inferContentType(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	default:
		return "application/octet-stream"
	}
}
