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

// WarmupData holds pre-selected inputs for warming up a workflow on a
// fresh pod. Loaded from *.warmup.json files alongside workflow JSON.
//
// Storage: warmup files are currently stored in the workflows ConfigMap,
// which has a 1MB K8s limit. Base64-encoded input images inflate ~33%.
// With two warmup files the ConfigMap is at
// ~536KB. If more workflows need warmup images, move image storage to
// S3 (downloaded once at startup) instead of embedding in the ConfigMap.
type WarmupData struct {
	Description string                    `json:"description"`
	Inputs      map[string]map[string]any `json:"inputs"`
	InputImages []WarmupInputImage        `json:"input_images"`
}

// WarmupInputImage is a base64-encoded image to upload to the pod before
// submitting the warmup prompt.
type WarmupInputImage struct {
	Node       string `json:"node"`        // workflow node ID (e.g., "41")
	Field      string `json:"field"`       // node field (e.g., "image")
	Filename   string `json:"filename"`    // filename to use on the pod
	DataBase64 string `json:"data_base64"` // base64-encoded image bytes
}

// LoadWarmupData reads all *.warmup.json files from dir and returns them
// keyed by workflow name (e.g., "t2i-qwen.warmup.json" -> "t2i-qwen").
// Returns an empty map (not an error) if no warmup files are found.
func LoadWarmupData(dir string) (map[string]*WarmupData, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading warmup directory: %w", err)
	}

	data := make(map[string]*WarmupData)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.HasSuffix(entry.Name(), ".warmup.json") {
			continue
		}

		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading warmup file %s: %w", entry.Name(), err)
		}

		var wd WarmupData
		if err := json.Unmarshal(raw, &wd); err != nil {
			return nil, fmt.Errorf("parsing warmup file %s: %w", entry.Name(), err)
		}

		name := strings.TrimSuffix(entry.Name(), ".warmup.json")
		data[name] = &wd
	}

	return data, nil
}
