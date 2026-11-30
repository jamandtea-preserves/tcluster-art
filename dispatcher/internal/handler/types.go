// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import "encoding/json"

// PromptRequest is the request body for submitting a workflow prompt.
// Inputs maps nodeID → fieldName → value, allowing callers to override
// specific fields in the base workflow.
type PromptRequest struct {
	Inputs map[string]map[string]any `json:"inputs"`
}

// PromptResponse is the response body after queuing a prompt.
//
// Pod, when set, is the IP of the ComfyUI pod that executed the prompt.
// Clients should round-trip this value as the ?pod=<ip> query parameter on
// subsequent GET /workflows/{name}/output/{filename} requests so the
// dispatcher fetches the result from the pod that actually produced it,
// rather than re-resolving the pool and potentially landing on a sibling
// pod that holds a same-named file from an earlier run. See design doc
// 014 §1 (docs/decisions/014-dispatcher-output-integrity.md).
type PromptResponse struct {
	PromptID string          `json:"prompt_id"`
	Status   string          `json:"status,omitempty"`
	Pod      string          `json:"pod,omitempty"`
	Outputs  json.RawMessage `json:"outputs,omitempty"`
}

// WorkflowInfo describes an available workflow.
type WorkflowInfo struct {
	Name string `json:"name"`
}

// ErrorResponse is returned when an error occurs.
type ErrorResponse struct {
	Error string `json:"error"`
}

// PoolStatus describes a running pool for the /pools endpoint.
type PoolStatus struct {
	Name        string   `json:"name"`
	Checkpoints []string `json:"checkpoints"`
	Workflows   []string `json:"workflows"`
	MinReplicas int32    `json:"min_replicas"`
	MaxReplicas int32    `json:"max_replicas"`
	// PeakVRAMMib is the maximum VRAM (MiB) any workflow in this pool
	// declares; drives the pod's nvidia.com/gpu.memory node affinity.
	// See tcluster design doc 015.
	PeakVRAMMib int    `json:"peak_vram_mib"`
	VRAMSource  string `json:"vram_source"`
}
