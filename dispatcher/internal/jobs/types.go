// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"encoding/json"
	"time"
)

// JobStatus represents the lifecycle state of a job.
type JobStatus string

const (
	StatusAccepted  JobStatus = "accepted"
	StatusUploading JobStatus = "uploading"
	StatusQueued    JobStatus = "queued"
	StatusRunning   JobStatus = "running"
	StatusCompleted JobStatus = "completed"
	StatusFailed    JobStatus = "failed"
	StatusTimeout   JobStatus = "timeout"
	StatusCancelled JobStatus = "cancelled"
)

// Job is the server-owned record for one ComfyUI prompt lifecycle.
// Fields map to the Redis hash model defined in design doc 010.
type Job struct {
	ID             string    `json:"job_id"`
	Workflow       string    `json:"workflow"`
	WorkflowSHA256 string    `json:"workflow_sha256"`
	Status         JobStatus `json:"status"`

	CreatedAt   time.Time  `json:"created_at"`
	DeadlineAt  time.Time  `json:"deadline"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	PoolName        string `json:"pool_name,omitempty"`
	PodIP           string `json:"pod_ip,omitempty"`
	ComfyUIPromptID string `json:"comfyui_prompt_id,omitempty"`

	InputsJSON    json.RawMessage `json:"inputs,omitempty"`
	EffectiveSeed *int64          `json:"effective_seed,omitempty"`
	LabelsJSON    json.RawMessage `json:"labels,omitempty"`

	IdempotencyKey string `json:"idempotency_key,omitempty"`

	InputArtifacts  []InputArtifact  `json:"inputs_captured,omitempty"`
	OutputArtifacts []OutputArtifact `json:"outputs,omitempty"`

	RawComfyUIHistory json.RawMessage `json:"raw_comfyui_history,omitempty"`

	Error *JobError `json:"error,omitempty"`

	DurationMS int64 `json:"duration_ms,omitempty"`
}

// JobError is a structured error attached to failed or timed-out jobs.
type JobError struct {
	Kind      string `json:"kind"`
	Stage     string `json:"stage"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// InputArtifact describes a file uploaded as part of a job's inputs.
type InputArtifact struct {
	ClientFilename string `json:"client_filename"`
	StoredFilename string `json:"stored_filename"`
	S3URI          string `json:"s3_uri"`
	Bytes          int64  `json:"bytes"`
	ContentType    string `json:"content_type"`
}

// OutputArtifact describes a single output produced by ComfyUI for a job.
type OutputArtifact struct {
	Index    int    `json:"index"`
	NodeID   string `json:"node_id"`
	Kind     string `json:"kind"`
	Format   string `json:"format"`
	FetchURL string `json:"fetch_url"`
	S3URI    string `json:"s3_uri"`
	Bytes    int64  `json:"bytes"`
}
