// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package fingerprint

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
)

// ErrMissingPeakVRAM indicates that a workflow's .meta.json file did not
// declare resources.peak_vram_mib. Per tcluster design doc 015 Decision 1, the static
// VRAM estimator is deleted — operator annotation is the only source of
// truth. Pools without declared peak VRAM are refused (see TC-015-10).
var ErrMissingPeakVRAM = errors.New("workflow meta file missing resources.peak_vram_mib")

// classTypeRole maps ComfyUI node class_type to (role, input key).
type classTypeRole struct {
	Role     ModelRole
	InputKey string
}

var classTypeRoles = map[string]classTypeRole{
	"CheckpointLoaderSimple": {RolePrimary, "ckpt_name"},
	"UNETLoader":             {RolePrimary, "unet_name"},
	"UnetLoaderGGUF":         {RolePrimary, "unet_name"}, // city96/ComfyUI-GGUF
	"CLIPLoader":             {RoleSecondary, "clip_name"},
	"VAELoader":              {RoleSecondary, "vae_name"},
	"ControlNetLoader":       {RoleSecondary, "control_net_name"},
	"IPAdapterModelLoader":   {RoleSecondary, "ipadapter_file"},
	"UpscaleModelLoader":     {RoleSecondary, "model_name"},
	"LoraLoader":             {RoleTransparent, "lora_name"},
	"LoraLoaderModelOnly":    {RoleTransparent, "lora_name"},
}

// FingerprintWorkflow analyzes a single workflow JSON and returns a manifest
// describing the models it references and their roles.
//
// Fingerprinting does NOT compute peak VRAM — that value comes from the
// workflow's .meta.json file via LoadWorkflowPeakVRAM or is injected by the
// caller from a parsed config.WorkflowMetadata. The resulting manifest has
// PeakVRAMMib == 0 and VRAMSource == "" until the caller fills them in.
func FingerprintWorkflow(name string, workflow json.RawMessage) (*WorkflowManifest, error) {
	// Parse the top-level workflow structure: map of nodeID -> node object.
	var nodes map[string]struct {
		ClassType string                 `json:"class_type"`
		Inputs    map[string]interface{} `json:"inputs"`
	}
	if err := json.Unmarshal(workflow, &nodes); err != nil {
		return nil, fmt.Errorf("parsing workflow %q: %w", name, err)
	}

	// Compute content hash of the raw workflow JSON for replay provenance.
	hash := sha256.Sum256(workflow)

	manifest := &WorkflowManifest{
		Name:            name,
		Sha256:          fmt.Sprintf("%x", hash),
		SecondaryModels: []string{},
		Loras:           []string{},
		AllModels:       []ModelRef{},
	}

	// Collect node IDs and sort for deterministic output.
	nodeIDs := make([]string, 0, len(nodes))
	for id := range nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

	for _, nodeID := range nodeIDs {
		node := nodes[nodeID]
		ctr, ok := classTypeRoles[node.ClassType]
		if !ok {
			continue
		}

		// Extract the model filename from the appropriate input key.
		rawVal, exists := node.Inputs[ctr.InputKey]
		if !exists {
			slog.Warn("model input key missing",
				"workflow", name,
				"node_id", nodeID,
				"class_type", node.ClassType,
				"expected_key", ctr.InputKey,
			)
			continue
		}

		fileName, ok := rawVal.(string)
		if !ok {
			slog.Warn("model input value is not a string",
				"workflow", name,
				"node_id", nodeID,
				"class_type", node.ClassType,
				"key", ctr.InputKey,
				"value", rawVal,
			)
			continue
		}

		ref := ModelRef{
			ClassType: node.ClassType,
			FileName:  fileName,
			Role:      ctr.Role,
		}
		manifest.AllModels = append(manifest.AllModels, ref)

		switch ctr.Role {
		case RolePrimary:
			// Use the first primary model as the checkpoint. If multiple
			// primaries exist, the first (by sorted node ID) wins.
			if manifest.Checkpoint == "" {
				manifest.Checkpoint = fileName
			}
		case RoleSecondary:
			manifest.SecondaryModels = append(manifest.SecondaryModels, fileName)
		case RoleTransparent:
			manifest.Loras = append(manifest.Loras, fileName)
		}
	}

	manifest.Pool = manifest.Checkpoint

	return manifest, nil
}

// FingerprintAll analyzes all workflows and returns a map of name -> manifest.
// Resulting manifests have PeakVRAMMib == 0; the caller must inject peak
// VRAM from workflow metadata (see ApplyPeakVRAMFromMetadata) or via
// LoadWorkflowPeakVRAM before feeding manifests into pool generation.
func FingerprintAll(workflows map[string]json.RawMessage) (map[string]*WorkflowManifest, error) {
	result := make(map[string]*WorkflowManifest, len(workflows))

	// Sort keys for deterministic ordering.
	names := make([]string, 0, len(workflows))
	for name := range workflows {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		manifest, err := FingerprintWorkflow(name, workflows[name])
		if err != nil {
			return nil, err
		}
		result[name] = manifest
	}
	return result, nil
}

// peakVRAMFile is the minimal JSON shape needed to decode
// resources.peak_vram_mib from a workflow's .meta.json.
type peakVRAMFile struct {
	Resources *struct {
		PeakVRAMMib    int    `json:"peak_vram_mib"`
		PeakVRAMSource string `json:"peak_vram_source"`
	} `json:"resources"`
}

// LoadWorkflowPeakVRAM reads a *.meta.json file from disk and returns the
// declared peak VRAM in MiB plus the free-text source marker. Returns
// ErrMissingPeakVRAM if the file exists but has no resources.peak_vram_mib
// field, or if the value is <= 0.
//
// This helper replaces the static VRAM estimator deleted in TC-015-03. It
// is used by the advisor and by reload paths that want a direct file load
// without going through the full config.LoadMetadata pipeline. Main.go's
// initial load uses config.LoadMetadata + ApplyPeakVRAMFromMetadata instead
// to avoid re-reading files.
func LoadWorkflowPeakVRAM(metaPath string) (peakMiB int, source string, err error) {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return 0, "", fmt.Errorf("reading meta file %s: %w", metaPath, err)
	}
	var parsed peakVRAMFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return 0, "", fmt.Errorf("parsing meta file %s: %w", metaPath, err)
	}
	if parsed.Resources == nil || parsed.Resources.PeakVRAMMib <= 0 {
		return 0, "", fmt.Errorf("%s: %w", metaPath, ErrMissingPeakVRAM)
	}
	return parsed.Resources.PeakVRAMMib, parsed.Resources.PeakVRAMSource, nil
}
