// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FieldRef identifies a specific field within a ComfyUI workflow node.
type FieldRef struct {
	Node  string `json:"node"`
	Field string `json:"field"`
}

// SizeRef maps width and height to their respective workflow node fields.
type SizeRef struct {
	Width  FieldRef `json:"width"`
	Height FieldRef `json:"height"`
}

// WorkflowResources captures resource requirements declared by the operator
// in a workflow's .meta.json file. Per tcluster design doc 015, PeakVRAMMib is the
// authoritative input to the dispatcher's nodeAffinity — it's derived from
// empirical DCGM measurements (or a conservative estimate pending
// measurement) and rounded up to the nearest 256 MiB above peak.
type WorkflowResources struct {
	// PeakVRAMMib is the declared maximum VRAM footprint in MiB, including
	// any operator-chosen safety margin above the measured peak.
	PeakVRAMMib int `json:"peak_vram_mib"`
	// PeakVRAMSource is free-text provenance — e.g., "measured-2026-04-12"
	// or "estimate-pending-measurement". The dispatcher propagates this to
	// PoolSpec.VRAMSource for observability.
	PeakVRAMSource string `json:"peak_vram_source,omitempty"`
	// PeakVRAMNotes is optional free-text explaining the number (e.g.,
	// which measurement run, what safety margin was applied).
	PeakVRAMNotes string `json:"peak_vram_notes,omitempty"`
	// PoolClass controls the KAI scheduler queue and K8s priority class
	// for pools containing this workflow. The value maps 1:1 to a KAI
	// queue name: "critical" (production game traffic, guaranteed GPU
	// scheduling) or "standard" (dev/eval, yields to production).
	// If omitted, defaults to "critical" for backward compatibility.
	PoolClass string `json:"pool_class,omitempty"`
	// Pool is an optional operator-assigned pool name, used by the
	// "manual" pool policy. If set, the workflow is placed in the named
	// pool instead of being auto-grouped. If omitted, the "manual"
	// policy assigns the workflow to a generic fallback pool.
	Pool string `json:"pool,omitempty"`
}

// WorkflowMetadata describes how an OpenAI-compatible API request maps to
// a ComfyUI workflow's node fields. It is loaded from *.meta.json files
// alongside workflow JSON files.
type WorkflowMetadata struct {
	Description    string                               `json:"description"`
	Type           string                               `json:"type"` // "generation", "edit", or "both"
	Prompt         FieldRef                             `json:"prompt"`
	NegativePrompt *FieldRef                            `json:"negative_prompt,omitempty"`
	Size           *SizeRef                             `json:"size,omitempty"`
	Image          *FieldRef                            `json:"image,omitempty"`
	Extra          map[string]FieldRef                  `json:"extra,omitempty"`
	QualityPresets map[string]map[string]map[string]any `json:"quality_presets,omitempty"`
	Resources      *WorkflowResources                   `json:"resources,omitempty"`
	// AnimationPlanTemplate is an opaque JSON blob forwarded verbatim to
	// clients via /workflows/{name}/meta. The dispatcher does not inspect
	// or validate its contents; it exists so workflows can carry consumer-
	// specific configuration through the metadata API without requiring
	// dispatcher code changes for each new schema. For example, a multi-
	// output workflow can declare which masks drive which client-side
	// renderer effects.
	AnimationPlanTemplate json.RawMessage `json:"animation_plan_template,omitempty"`
}

// validMetadataTypes is the set of allowed WorkflowMetadata.Type values.
var validMetadataTypes = map[string]bool{
	"generation": true,
	"edit":       true,
	"both":       true,
}

// validPoolClasses is the set of allowed WorkflowResources.PoolClass values.
// An empty string is valid (defaults to "critical" at injection time).
var validPoolClasses = map[string]bool{
	"":         true,
	"critical": true,
	"standard": true,
}

// LoadMetadata reads all *.meta.json files from dir and returns them keyed
// by workflow name (e.g., "example.meta.json" -> "example").
// Returns an empty map (not an error) if no .meta.json files are found.
func LoadMetadata(dir string) (map[string]*WorkflowMetadata, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading metadata directory: %w", err)
	}

	metadata := make(map[string]*WorkflowMetadata)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.HasSuffix(entry.Name(), ".meta.json") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading metadata file %s: %w", entry.Name(), err)
		}

		var meta WorkflowMetadata
		if err := json.Unmarshal(data, &meta); err != nil {
			return nil, fmt.Errorf("parsing metadata file %s: %w", entry.Name(), err)
		}

		if !validMetadataTypes[meta.Type] {
			return nil, fmt.Errorf("invalid type %q in metadata file %s: must be one of generation, edit, both", meta.Type, entry.Name())
		}

		if meta.Resources != nil && !validPoolClasses[meta.Resources.PoolClass] {
			return nil, fmt.Errorf("invalid pool_class %q in metadata file %s: must be one of critical, standard", meta.Resources.PoolClass, entry.Name())
		}

		name := strings.TrimSuffix(entry.Name(), ".meta.json")
		metadata[name] = &meta
	}

	return metadata, nil
}
