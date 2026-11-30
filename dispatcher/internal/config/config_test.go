// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadWorkflows_ValidDir(t *testing.T) {
	dir := t.TempDir()

	wf := `{"1":{"class_type":"CheckpointLoaderSimple","inputs":{"ckpt_name":"model.safetensors"}}}`
	if err := os.WriteFile(filepath.Join(dir, "test-wf.json"), []byte(wf), 0644); err != nil {
		t.Fatal(err)
	}

	workflows, err := LoadWorkflows(dir)
	if err != nil {
		t.Fatalf("LoadWorkflows: %v", err)
	}
	if len(workflows) != 1 {
		t.Fatalf("expected 1 workflow, got %d", len(workflows))
	}
	raw, ok := workflows["test-wf"]
	if !ok {
		t.Fatal("expected 'test-wf' workflow")
	}
	if !json.Valid(raw) {
		t.Error("workflow is not valid JSON")
	}
}

func TestLoadWorkflows_EmptyDir(t *testing.T) {
	dir := t.TempDir()
	workflows, err := LoadWorkflows(dir)
	if err != nil {
		t.Fatalf("LoadWorkflows on empty dir: %v", err)
	}
	if len(workflows) != 0 {
		t.Errorf("expected empty map, got %d entries", len(workflows))
	}
}

func TestLoadWorkflows_TempDir(t *testing.T) {
	dir := t.TempDir()

	// Write a valid JSON file.
	if err := os.WriteFile(filepath.Join(dir, "test.json"), []byte(`{"1":{"class_type":"Foo","inputs":{}}}`), 0644); err != nil {
		t.Fatal(err)
	}
	// Write a non-JSON file (should be ignored).
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	workflows, err := LoadWorkflows(dir)
	if err != nil {
		t.Fatalf("LoadWorkflows: %v", err)
	}
	if len(workflows) != 1 {
		t.Fatalf("expected 1 workflow, got %d", len(workflows))
	}
	if _, ok := workflows["test"]; !ok {
		t.Error("expected 'test' workflow")
	}
}

func TestLoadWorkflows_InvalidJSON(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{invalid`), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadWorkflows(dir)
	if err == nil {
		t.Error("expected error for invalid JSON, got nil")
	}
}

func TestLoadWorkflows_NonexistentDir(t *testing.T) {
	_, err := LoadWorkflows("/nonexistent/path/that/does/not/exist")
	if err == nil {
		t.Error("expected error for nonexistent directory, got nil")
	}
}

func TestLoadPoolConfig_ValidFile(t *testing.T) {
	tests := []struct {
		name       string
		yaml       string
		wantPolicy string
		wantMin    int32
		wantMax    int32
	}{
		{
			name:       "optimized policy",
			yaml:       "policy: optimized\nminReplicas: 2\nmaxReplicas: 5\n",
			wantPolicy: "optimized",
			wantMin:    2,
			wantMax:    5,
		},
		{
			name:       "single policy",
			yaml:       "policy: single\nminReplicas: 0\nmaxReplicas: 10\n",
			wantPolicy: "single",
			wantMin:    0,
			wantMax:    10,
		},
		{
			name:       "none policy",
			yaml:       "policy: none\nminReplicas: 0\nmaxReplicas: 0\n",
			wantPolicy: "none",
			wantMin:    0,
			wantMax:    0,
		},
		{
			name:       "partial config uses defaults for missing fields",
			yaml:       "policy: optimized\n",
			wantPolicy: "optimized",
			wantMin:    1,
			wantMax:    3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pool.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadPoolConfig(path)
			if err != nil {
				t.Fatalf("LoadPoolConfig: %v", err)
			}
			if cfg.Policy != tt.wantPolicy {
				t.Errorf("Policy = %q, want %q", cfg.Policy, tt.wantPolicy)
			}
			if cfg.MinReplicas != tt.wantMin {
				t.Errorf("MinReplicas = %d, want %d", cfg.MinReplicas, tt.wantMin)
			}
			if cfg.MaxReplicas != tt.wantMax {
				t.Errorf("MaxReplicas = %d, want %d", cfg.MaxReplicas, tt.wantMax)
			}
		})
	}
}

func TestLoadPoolConfig_InvalidPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.yaml")
	if err := os.WriteFile(path, []byte("policy: chaos\nminReplicas: 1\nmaxReplicas: 3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadPoolConfig(path)
	if err == nil {
		t.Error("expected error for invalid policy, got nil")
	}
}

func TestLoadPoolConfig_InvalidReplicas(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "negative minReplicas",
			yaml: "policy: single\nminReplicas: -1\nmaxReplicas: 3\n",
		},
		{
			name: "max less than min",
			yaml: "policy: single\nminReplicas: 5\nmaxReplicas: 2\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pool.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadPoolConfig(path)
			if err == nil {
				t.Error("expected error for invalid replicas, got nil")
			}
		})
	}
}

func TestLoadPoolConfig_MissingFile(t *testing.T) {
	cfg, err := LoadPoolConfig(filepath.Join(t.TempDir(), "nonexistent.yaml"))
	if err != nil {
		t.Fatalf("LoadPoolConfig on missing file: %v", err)
	}
	def := DefaultPoolConfig()
	if cfg.Policy != def.Policy {
		t.Errorf("Policy = %q, want default %q", cfg.Policy, def.Policy)
	}
	if cfg.MinReplicas != def.MinReplicas {
		t.Errorf("MinReplicas = %d, want default %d", cfg.MinReplicas, def.MinReplicas)
	}
	if cfg.MaxReplicas != def.MaxReplicas {
		t.Errorf("MaxReplicas = %d, want default %d", cfg.MaxReplicas, def.MaxReplicas)
	}
}

func TestReplicasForPoolClass(t *testing.T) {
	cfg := &PoolConfig{
		MinReplicas: 2,
		MaxReplicas: 6,
		PoolClassDefaults: map[string]PoolClassDefaults{
			"critical": {Replicas: 3},
			"standard": {Replicas: 1},
		},
	}

	if got := cfg.ReplicasForPoolClass("critical"); got != 3 {
		t.Errorf("critical: got %d, want 3", got)
	}
	if got := cfg.ReplicasForPoolClass("standard"); got != 1 {
		t.Errorf("standard: got %d, want 1", got)
	}
	// Unknown pool class falls back to global MinReplicas.
	if got := cfg.ReplicasForPoolClass("unknown"); got != 2 {
		t.Errorf("unknown: got %d, want 2 (global fallback)", got)
	}
	// Nil poolClassDefaults falls back to global.
	cfgNone := &PoolConfig{MinReplicas: 3, MaxReplicas: 5}
	if got := cfgNone.ReplicasForPoolClass("critical"); got != 3 {
		t.Errorf("no defaults: got %d, want 3", got)
	}
}

func TestLoadPoolConfig_PoolClassDefaults(t *testing.T) {
	yaml := `
policy: optimized
minReplicas: 2
maxReplicas: 6
poolClassDefaults:
  critical:
    replicas: 2
  standard:
    replicas: 1
`
	path := filepath.Join(t.TempDir(), "pool.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadPoolConfig(path)
	if err != nil {
		t.Fatalf("LoadPoolConfig: %v", err)
	}
	if len(cfg.PoolClassDefaults) != 2 {
		t.Fatalf("PoolClassDefaults count = %d, want 2", len(cfg.PoolClassDefaults))
	}
	if cfg.PoolClassDefaults["critical"].Replicas != 2 {
		t.Errorf("critical replicas = %d, want 2", cfg.PoolClassDefaults["critical"].Replicas)
	}
	if cfg.PoolClassDefaults["standard"].Replicas != 1 {
		t.Errorf("standard replicas = %d, want 1", cfg.PoolClassDefaults["standard"].Replicas)
	}
}

func TestLoadPoolConfig_InvalidPoolClassReplicas(t *testing.T) {
	yaml := `
policy: optimized
minReplicas: 1
maxReplicas: 3
poolClassDefaults:
  standard:
    replicas: -1
`
	path := filepath.Join(t.TempDir(), "pool.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadPoolConfig(path)
	if err == nil {
		t.Error("expected error for negative poolClassDefaults replicas, got nil")
	}
}

func TestWarmupWorkflowForCheckpoint(t *testing.T) {
	cfg := &PoolConfig{
		PoolClassDefaults: map[string]PoolClassDefaults{
			"critical": {WarmupWorkflow: "t2i-qwen"},
		},
		WarmupOverrides: map[string]WarmupOverride{
			"qwen_edit.safetensors": {Workflow: "edit-qwen"},
		},
	}

	// Per-checkpoint override wins.
	if got := cfg.WarmupWorkflowForCheckpoint("qwen_edit.safetensors", "critical"); got != "edit-qwen" {
		t.Errorf("checkpoint override: got %q, want %q", got, "edit-qwen")
	}

	// No checkpoint override → falls back to pool class default.
	if got := cfg.WarmupWorkflowForCheckpoint("qwen_fp8.safetensors", "critical"); got != "t2i-qwen" {
		t.Errorf("pool class default: got %q, want %q", got, "t2i-qwen")
	}

	// No checkpoint override, no pool class default → empty (caller defaults to Workflows[0]).
	if got := cfg.WarmupWorkflowForCheckpoint("qwen_fp8.safetensors", "standard"); got != "" {
		t.Errorf("no config: got %q, want empty", got)
	}

	// Nil maps → empty.
	cfgNone := &PoolConfig{}
	if got := cfgNone.WarmupWorkflowForCheckpoint("anything", "critical"); got != "" {
		t.Errorf("nil maps: got %q, want empty", got)
	}
}

func TestLoadPoolConfig_WarmupOverrides(t *testing.T) {
	yaml := `
policy: optimized
minReplicas: 1
maxReplicas: 3
warmupOverrides:
  qwen_image_2512_fp8_e4m3fn.safetensors:
    workflow: t2i-qwen
  qwen_image_edit_2511_bf16.safetensors:
    workflow: edit-qwen
`
	path := filepath.Join(t.TempDir(), "pool.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadPoolConfig(path)
	if err != nil {
		t.Fatalf("LoadPoolConfig: %v", err)
	}
	if len(cfg.WarmupOverrides) != 2 {
		t.Fatalf("WarmupOverrides count = %d, want 2", len(cfg.WarmupOverrides))
	}
	if cfg.WarmupOverrides["qwen_image_2512_fp8_e4m3fn.safetensors"].Workflow != "t2i-qwen" {
		t.Errorf("t2i warmup = %q, want t2i-qwen", cfg.WarmupOverrides["qwen_image_2512_fp8_e4m3fn.safetensors"].Workflow)
	}
	if cfg.WarmupOverrides["qwen_image_edit_2511_bf16.safetensors"].Workflow != "edit-qwen" {
		t.Errorf("edit warmup = %q, want edit-qwen", cfg.WarmupOverrides["qwen_image_edit_2511_bf16.safetensors"].Workflow)
	}
}

func TestLoadPoolConfig_InvalidYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.yaml")
	if err := os.WriteFile(path, []byte(":\n  :\n    - ]["), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadPoolConfig(path)
	if err == nil {
		t.Error("expected error for invalid YAML, got nil")
	}
}
