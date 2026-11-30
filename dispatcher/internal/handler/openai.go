// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/workflow"
)

// parseSizeString parses an OpenAI-style size string like "1024x1024" into
// width and height integers.
func parseSizeString(s string) (width, height int, err error) {
	if s == "" {
		return 0, 0, fmt.Errorf("empty size string")
	}

	parts := strings.SplitN(s, "x", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid size format %q: expected WIDTHxHEIGHT", s)
	}

	width, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid width in size %q: %w", s, err)
	}
	height, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid height in size %q: %w", s, err)
	}

	if width <= 0 || height <= 0 {
		return 0, 0, fmt.Errorf("size dimensions must be positive, got %dx%d", width, height)
	}

	return width, height, nil
}

// buildOverridesFromMeta translates OpenAI request parameters into ComfyUI
// node field overrides using the metadata field reference mappings.
func buildOverridesFromMeta(meta *config.WorkflowMetadata, req ImageGenerationRequest) map[string]map[string]any {
	overrides := make(map[string]map[string]any)

	setOverride := func(ref config.FieldRef, value any) {
		if overrides[ref.Node] == nil {
			overrides[ref.Node] = make(map[string]any)
		}
		overrides[ref.Node][ref.Field] = value
	}

	// Map prompt.
	setOverride(meta.Prompt, req.Prompt)

	// Map negative prompt if the metadata defines it and the request includes one
	// via extra_body (OpenAI API doesn't have a native negative_prompt field).
	if meta.NegativePrompt != nil {
		if negPrompt, ok := req.ExtraBody["negative_prompt"]; ok {
			setOverride(*meta.NegativePrompt, negPrompt)
		}
	}

	// Map size if provided and metadata defines size mappings.
	if req.Size != "" && meta.Size != nil {
		width, height, err := parseSizeString(req.Size)
		if err == nil {
			setOverride(meta.Size.Width, width)
			setOverride(meta.Size.Height, height)
		}
	}

	// Apply quality preset if provided and defined in metadata.
	if req.Quality != "" && meta.QualityPresets != nil {
		if preset, ok := meta.QualityPresets[req.Quality]; ok {
			for nodeID, fields := range preset {
				if overrides[nodeID] == nil {
					overrides[nodeID] = make(map[string]any)
				}
				for fieldName, value := range fields {
					overrides[nodeID][fieldName] = value
				}
			}
		}
	}

	// Map extra fields from ExtraBody.
	if meta.Extra != nil && req.ExtraBody != nil {
		for key, ref := range meta.Extra {
			// Skip negative_prompt since it's handled above.
			if key == "negative_prompt" {
				continue
			}
			if value, ok := req.ExtraBody[key]; ok {
				setOverride(ref, value)
			}
		}
	}

	return overrides
}

// Aliases for workflow package functions used by handler code.
// These keep the diff minimal — call sites use the short names.
var (
	extractOutputImages = workflow.ExtractOutputImages
	filterOutputs       = workflow.FilterOutputs
	copyOverrides       = workflow.CopyOverrides
	ensureRandomSeed    = workflow.EnsureRandomSeed
	incrementSeed       = workflow.IncrementSeed
)
