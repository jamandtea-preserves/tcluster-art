// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// LoadWorkflows reads all *.json files from dir and returns them keyed by
// filename stem (e.g., "example.json" -> "example").
// If the directory contains no workflow files, an empty map is returned for
// graceful degradation (the dispatcher can start with no workflows).
func LoadWorkflows(dir string) (map[string]json.RawMessage, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading workflow directory: %w", err)
	}

	workflows := make(map[string]json.RawMessage)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".meta.json") || strings.HasSuffix(entry.Name(), ".warmup.json") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading workflow %s: %w", entry.Name(), err)
		}

		// Validate it's valid JSON.
		if !json.Valid(data) {
			return nil, fmt.Errorf("invalid JSON in workflow %s", entry.Name())
		}

		name := strings.TrimSuffix(entry.Name(), ".json")
		workflows[name] = json.RawMessage(data)
	}

	return workflows, nil
}

// CheckpointOverride is an operator-provided bump for a specific checkpoint
// file's VRAM requirement, applied on top of the workflow-declared value.
//
// Per tcluster design doc 015 Decision 2, overrides are keyed by /checkpoint filename/
// (the operator-controlled input) rather than by the dispatcher-derived pool
// name. The resolver takes max(workflow-derived peak, override value); it
// never lowers the requirement. If an override key matches no active
// checkpoint in the workflow set, the dispatcher logs a warning but does
// not fail startup.
type CheckpointOverride struct {
	// PeakVramMib is an operator-provided VRAM floor for any pool using
	// this checkpoint — e.g., extra headroom for memory fragmentation or
	// concurrent-request reserve.
	PeakVramMib int `yaml:"peakVramMib"`
}

// PoolClassDefaults defines per-pool-class configuration overrides.
type PoolClassDefaults struct {
	Replicas       int32  `yaml:"replicas"`
	WarmupWorkflow string `yaml:"warmupWorkflow"`
}

// WarmupOverride provides a per-checkpoint warmup workflow override.
// Keyed by checkpoint filename (matching the checkpointOverrides pattern).
type WarmupOverride struct {
	Workflow string `yaml:"workflow"`
}

// PoolConfig controls pool sizing and the active scheduling policy.
type PoolConfig struct {
	Policy      string `yaml:"policy"`
	MinReplicas int32  `yaml:"minReplicas"`
	MaxReplicas int32  `yaml:"maxReplicas"`
	// PoolClassDefaults provides per-pool-class configuration overrides.
	// If a pool's pool_class has an entry here, its replica count is
	// used instead of the top-level MinReplicas.
	PoolClassDefaults map[string]PoolClassDefaults `yaml:"poolClassDefaults,omitempty"`
	// WarmupOverrides is an optional map of checkpoint filename →
	// warmup workflow name. Overrides the default warmup workflow
	// (first alphabetically in pool) for pools using this checkpoint.
	WarmupOverrides map[string]WarmupOverride `yaml:"warmupOverrides,omitempty"`
	// CheckpointOverrides is an optional map of checkpoint filename →
	// override. See tcluster design doc 015 Decision 2 and TC-015-11.
	CheckpointOverrides map[string]CheckpointOverride `yaml:"checkpointOverrides,omitempty"`
}

// ReplicasForPoolClass returns the desired replica count for a given pool
// class. If poolClassDefaults has an entry with a non-zero replicas value,
// that is used; otherwise the global MinReplicas applies.
func (c *PoolConfig) ReplicasForPoolClass(poolClass string) int32 {
	if c.PoolClassDefaults != nil {
		if pcd, ok := c.PoolClassDefaults[poolClass]; ok && pcd.Replicas > 0 {
			return pcd.Replicas
		}
	}
	return c.MinReplicas
}

// WarmupWorkflowForCheckpoint returns the warmup workflow override for a
// checkpoint, checking warmupOverrides first, then poolClassDefaults.
// Returns "" if no override is configured (caller should fall back to
// the first workflow in the pool).
func (c *PoolConfig) WarmupWorkflowForCheckpoint(checkpoint, poolClass string) string {
	if c.WarmupOverrides != nil {
		if wo, ok := c.WarmupOverrides[checkpoint]; ok && wo.Workflow != "" {
			return wo.Workflow
		}
	}
	if c.PoolClassDefaults != nil {
		if pcd, ok := c.PoolClassDefaults[poolClass]; ok && pcd.WarmupWorkflow != "" {
			return pcd.WarmupWorkflow
		}
	}
	return ""
}

// validPolicies is the set of allowed policy values.
var validPolicies = map[string]bool{
	"optimized":    true,
	"single":       true,
	"per-workflow": true,
	"manual":       true,
	"none":         true,
}

// DefaultPoolConfig returns a PoolConfig with sensible defaults.
func DefaultPoolConfig() *PoolConfig {
	return &PoolConfig{
		Policy:      "single",
		MinReplicas: 1,
		MaxReplicas: 3,
	}
}

// LoadPoolConfig reads a YAML file at path and returns the parsed PoolConfig.
// If the file does not exist, a default config is returned. The function
// validates that the policy is one of "optimized", "single", "per-workflow", "manual", or "none", and
// that MinReplicas >= 0 and MaxReplicas >= MinReplicas.
func LoadPoolConfig(path string) (*PoolConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultPoolConfig(), nil
		}
		return nil, fmt.Errorf("reading pool config: %w", err)
	}

	cfg := DefaultPoolConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing pool config YAML: %w", err)
	}

	if !validPolicies[cfg.Policy] {
		return nil, fmt.Errorf("invalid pool policy %q: must be one of optimized, single, per-workflow, manual, none", cfg.Policy)
	}
	if cfg.MinReplicas < 0 {
		return nil, fmt.Errorf("minReplicas must be >= 0, got %d", cfg.MinReplicas)
	}
	if cfg.MaxReplicas < cfg.MinReplicas {
		return nil, fmt.Errorf("maxReplicas (%d) must be >= minReplicas (%d)", cfg.MaxReplicas, cfg.MinReplicas)
	}
	for pc, pcd := range cfg.PoolClassDefaults {
		if pcd.Replicas < 0 {
			return nil, fmt.Errorf("poolClassDefaults[%q].replicas must be >= 0, got %d", pc, pcd.Replicas)
		}
	}

	return cfg, nil
}
