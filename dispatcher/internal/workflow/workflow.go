// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package workflow provides shared utilities for manipulating ComfyUI
// workflow JSON: input merging, seed management, and output extraction.
// These functions are used by both the handler (native + OpenAI endpoints)
// and the job worker (async job execution).
package workflow

import (
	"encoding/json"
	"math/rand/v2"
	"sort"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
)

// ComfyUIImage represents a single image entry in ComfyUI's output structure.
type ComfyUIImage struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

// ComfyUINodeOutput represents one node's output in ComfyUI's completion response.
type ComfyUINodeOutput struct {
	Images []ComfyUIImage `json:"images"`
}

// MergeInputs deep-merges the provided inputs into a copy of the base workflow.
// The workflow JSON has structure {"nodeID": {"class_type": "...", "inputs": {...}}, ...}.
// The inputs map has nodeID -> fieldName -> value.
func MergeInputs(baseWorkflow json.RawMessage, inputs map[string]map[string]any) (json.RawMessage, error) {
	if len(inputs) == 0 {
		return baseWorkflow, nil
	}

	var workflow map[string]map[string]any
	if err := json.Unmarshal(baseWorkflow, &workflow); err != nil {
		return nil, err
	}

	for nodeID, fields := range inputs {
		node, ok := workflow[nodeID]
		if !ok {
			continue // Skip unknown nodes.
		}
		nodeInputs, ok := node["inputs"]
		if !ok {
			continue
		}
		// nodeInputs is map[string]any from the JSON unmarshal.
		inputsMap, ok := nodeInputs.(map[string]any)
		if !ok {
			continue
		}
		for fieldName, value := range fields {
			inputsMap[fieldName] = value
		}
	}

	return json.Marshal(workflow)
}

// EnsureRandomSeed injects a random seed into the overrides if the workflow
// metadata defines a seed extra field and the caller hasn't already set one.
// This prevents ComfyUI's execution cache from returning stale results when
// the same inputs are submitted multiple times.
func EnsureRandomSeed(meta *config.WorkflowMetadata, overrides map[string]map[string]any) {
	if meta == nil || meta.Extra == nil {
		return
	}
	seedRef, ok := meta.Extra["seed"]
	if !ok {
		return
	}
	// Check if the caller already provided a seed override.
	if nodeFields, ok := overrides[seedRef.Node]; ok {
		if _, ok := nodeFields[seedRef.Field]; ok {
			return // Caller set the seed explicitly — respect it.
		}
	}
	// Inject a random seed.
	if overrides[seedRef.Node] == nil {
		overrides[seedRef.Node] = make(map[string]any)
	}
	overrides[seedRef.Node][seedRef.Field] = rand.Int64N(1 << 53)
}

// IncrementSeed adds offset to a seed value. It handles both float64
// (from JSON unmarshaling) and int types.
func IncrementSeed(seedVal any, offset int) any {
	switch v := seedVal.(type) {
	case float64:
		return v + float64(offset)
	case int:
		return v + offset
	case int64:
		return v + int64(offset)
	default:
		return seedVal
	}
}

// CopyOverrides creates a deep copy of the overrides map so that per-iteration
// modifications (e.g., seed incrementing) don't affect the base overrides.
func CopyOverrides(src map[string]map[string]any) map[string]map[string]any {
	dst := make(map[string]map[string]any, len(src))
	for nodeID, fields := range src {
		dstFields := make(map[string]any, len(fields))
		for k, v := range fields {
			dstFields[k] = v
		}
		dst[nodeID] = dstFields
	}
	return dst
}

// ParseOutputMap unmarshals ComfyUI's outputs JSON into a map of node ID → node output.
// Returns nil if outputs is empty or malformed.
func ParseOutputMap(outputs json.RawMessage) map[string]ComfyUINodeOutput {
	if len(outputs) == 0 {
		return nil
	}
	var m map[string]ComfyUINodeOutput
	if err := json.Unmarshal(outputs, &m); err != nil {
		return nil
	}
	return m
}

// ExtractOutputImages extracts image filenames from ComfyUI completion outputs.
// Only SaveImage outputs (type "output") are collected; PreviewImage temp files
// and any other non-output types are skipped. Results are sorted by node ID for
// deterministic ordering.
//
// ComfyUI outputs have the structure:
//
//	{"nodeID": {"images": [{"filename": "output_00001_.png", "subfolder": "", "type": "output"}]}}
func ExtractOutputImages(outputs json.RawMessage) []string {
	outputMap := ParseOutputMap(outputs)
	if outputMap == nil {
		return nil
	}

	nodeIDs := make([]string, 0, len(outputMap))
	for nodeID := range outputMap {
		nodeIDs = append(nodeIDs, nodeID)
	}
	sort.Strings(nodeIDs)

	var filenames []string
	for _, nodeID := range nodeIDs {
		for _, img := range outputMap[nodeID].Images {
			if img.Filename != "" && img.Type == "output" {
				filenames = append(filenames, img.Filename)
			}
		}
	}

	return filenames
}

// FilterOutputs returns a copy of the ComfyUI outputs JSON with non-output
// images (PreviewImage temp files, etc.) stripped. Nodes left with zero images
// are removed entirely. This ensures the native /prompt response only contains
// images that are fetchable via /view.
func FilterOutputs(outputs json.RawMessage) json.RawMessage {
	outputMap := ParseOutputMap(outputs)
	if outputMap == nil {
		return outputs
	}

	filtered := make(map[string]ComfyUINodeOutput, len(outputMap))
	for nodeID, node := range outputMap {
		var kept []ComfyUIImage
		for _, img := range node.Images {
			if img.Type == "output" {
				kept = append(kept, img)
			}
		}
		if len(kept) > 0 {
			filtered[nodeID] = ComfyUINodeOutput{Images: kept}
		}
	}

	data, err := json.Marshal(filtered)
	if err != nil {
		return outputs // fall back to unfiltered on marshal error
	}
	return data
}

// SeedValue extracts the effective seed value from overrides given a workflow
// metadata definition. Returns the seed as int64 and true if found, or 0 and
// false if the workflow has no seed concept or no seed was set.
func SeedValue(meta *config.WorkflowMetadata, overrides map[string]map[string]any) (int64, bool) {
	if meta == nil || meta.Extra == nil {
		return 0, false
	}
	seedRef, ok := meta.Extra["seed"]
	if !ok {
		return 0, false
	}
	nodeFields, ok := overrides[seedRef.Node]
	if !ok {
		return 0, false
	}
	seedVal, ok := nodeFields[seedRef.Field]
	if !ok {
		return 0, false
	}
	switch v := seedVal.(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	default:
		return 0, false
	}
}
