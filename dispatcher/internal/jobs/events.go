// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"encoding/json"
	"time"
)

// Bento event type constants. Every event type is prefixed with "comfyui/".
const (
	EventJobCreated         = "comfyui/job_created"
	EventJobUploading       = "comfyui/job_uploading"
	EventJobInputsCaptured  = "comfyui/job_inputs_captured"
	EventJobPodAssigned     = "comfyui/job_pod_assigned"
	EventJobSubmitted       = "comfyui/job_submitted"
	EventJobQueued          = "comfyui/job_queued"
	EventJobRunning         = "comfyui/job_running"
	EventJobOutputsCaptured = "comfyui/job_outputs_captured"
	EventJobCompleted       = "comfyui/job_completed"
	EventJobFailed          = "comfyui/job_failed"
	EventJobTimeout         = "comfyui/job_timeout"
	EventJobCancelled       = "comfyui/job_cancelled"
)

// EventEnvelope is the Bento event envelope from design doc 010.
// All events share this shape; downstream consumers stitch by JobID.
type EventEnvelope struct {
	Source         string          `json:"source"`
	Timestamp      string          `json:"timestamp"`
	EventType      string          `json:"event_type"`
	JobID          string          `json:"job_id"`
	Workflow       string          `json:"workflow"`
	WorkflowSHA256 string          `json:"workflow_sha256"`
	Labels         json.RawMessage `json:"labels,omitempty"`
	EffectiveSeed  *int64          `json:"effective_seed,omitempty"`
	Data           map[string]any  `json:"data"`
}

// NewEvent constructs an EventEnvelope for the given job and event type.
// Source is always "comfyui-dispatcher". Timestamp is RFC3339Nano UTC now.
// Job-level fields (JobID, Workflow, WorkflowSHA256, Labels, EffectiveSeed)
// are copied from the job record.
func NewEvent(job *Job, eventType string, data map[string]any) EventEnvelope {
	if data == nil {
		data = make(map[string]any)
	}
	return EventEnvelope{
		Source:         "comfyui-dispatcher",
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		EventType:      eventType,
		JobID:          job.ID,
		Workflow:       job.Workflow,
		WorkflowSHA256: job.WorkflowSHA256,
		Labels:         job.LabelsJSON,
		EffectiveSeed:  job.EffectiveSeed,
		Data:           data,
	}
}

// MarshalForStream returns a flat map suitable for Redis XADD.
// The returned map contains "job_id", "event_type", and "data" (the full
// envelope serialized as a JSON string).
func (e *EventEnvelope) MarshalForStream() (map[string]any, error) {
	dataBytes, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"job_id":     e.JobID,
		"event_type": e.EventType,
		"data":       string(dataBytes),
	}, nil
}
