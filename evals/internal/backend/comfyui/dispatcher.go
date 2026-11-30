// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package comfyui is the "comfyui-jobs" provider: a client for the
// platform dispatcher's /v1/jobs API. It hosts the low-level
// Submit/Get/Fetch/Cancel surface (type Dispatcher, implemented by
// JobsAPIDispatcher and FakeDispatcher) plus a Backend wrapper that
// satisfies backend.Backend for the run orchestrator.
package comfyui

import (
	"context"
	"encoding/json"
	"time"
)

// Dispatcher is the seam between the provider and the job executor.
type Dispatcher interface {
	// Submit creates a new job. Returns when the dispatcher has
	// acknowledged the request, not when the job has completed.
	Submit(ctx context.Context, req SubmitRequest) (JobRef, error)

	// Get fetches the current state of a job by ID.
	Get(ctx context.Context, id string) (*Job, error)

	// Fetch downloads the bytes of a specific output from a completed job.
	Fetch(ctx context.Context, id string, outputIndex int) ([]byte, error)

	// Cancel requests cancellation of an in-flight job.
	Cancel(ctx context.Context, id string) error
}

// SubmitRequest is the payload for creating a new job.
type SubmitRequest struct {
	Workflow        string
	Inputs          map[string]map[string]any
	Files           []InputFile
	IdempotencyKey  string
	Labels          map[string]string
	DeadlineSeconds int
}

// InputFile is a file to upload alongside the job. Inputs refer to it
// with the dispatcher's {"$file": "<Filename>"} placeholder.
type InputFile struct {
	Filename    string
	ContentType string
	Data        []byte
}

// JobRef is the acknowledgement returned by Submit.
type JobRef struct {
	ID       string
	Status   JobStatus
	Deadline time.Time
}

// Job is the full job record.
type Job struct {
	ID             string
	Workflow       string
	Status         JobStatus
	Labels         map[string]string
	IdempotencyKey string
	CreatedAt      time.Time
	StartedAt      time.Time
	CompletedAt    time.Time
	EffectiveSeed  *int64
	WorkflowSHA256 string
	Inputs         map[string]map[string]any
	Outputs        []JobOutput
	RawHistory     json.RawMessage
	Error          *JobError
}

// JobOutput describes one output artifact from a completed job.
type JobOutput struct {
	Index  int
	NodeID string
	Kind   string
	Format string
	S3URI  string
	Bytes  int64
}

// JobError is a structured error from a failed job.
type JobError struct {
	Kind      string `json:"kind"`
	Stage     string `json:"stage"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func (e *JobError) Error() string { return e.Message }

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

// IsTerminal returns true if the status is a final state.
func (s JobStatus) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusTimeout, StatusCancelled:
		return true
	}
	return false
}
