// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package pool

import (
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
)

func defaultCfg() *config.PoolConfig {
	return &config.PoolConfig{
		Policy:      "single",
		MinReplicas: 1,
		MaxReplicas: 5,
	}
}

func testManifests() map[string]*fingerprint.WorkflowManifest {
	return map[string]*fingerprint.WorkflowManifest{
		"wf-sd15": {
			Name:            "wf-sd15",
			Checkpoint:      "sd15.safetensors",
			SecondaryModels: []string{},
			Loras:           []string{},
			PeakVRAMMib:     4000,
			VRAMSource:      "measured-test",
		},
		"wf-flux": {
			Name:            "wf-flux",
			Checkpoint:      "flux1-dev.safetensors",
			SecondaryModels: []string{"controlnet-depth.safetensors"},
			Loras:           []string{"detail-tweaker.safetensors"},
			PeakVRAMMib:     20500,
			VRAMSource:      "measured-test",
		},
		"wf-flux-simple": {
			Name:            "wf-flux-simple",
			Checkpoint:      "flux1-dev.safetensors",
			SecondaryModels: []string{},
			Loras:           []string{},
			PeakVRAMMib:     18000,
			VRAMSource:      "measured-test",
		},
	}
}

func TestSanitizePoolName(t *testing.T) {
	tests := []struct {
		input  string
		maxLen int
		want   string
	}{
		{"flux1-dev.safetensors", 0, "flux1-dev"},
		{"sd_xl_base_1.0.safetensors", 0, "sd-xl-base-1-0"},
		{"UPPER_CASE_Model.ckpt", 0, "upper-case-model"},
		{"model with spaces.safetensors", 0, "model-with-spaces"},
		{"a/b/c.safetensors", 0, "a-b-c"},
		{"---leading-trailing---.safetensors", 0, "leading-trailing"},
		{"no-extension", 0, "no-extension"},
		{"simple.pt", 0, "simple"},
		{"", 0, ""},
		// Default truncation at 63.
		{
			"this-is-a-very-long-checkpoint-name-that-exceeds-the-sixty-three-character-limit.safetensors",
			0,
			"this-is-a-very-long-checkpoint-name-that-exceeds-the-sixty-thre",
		},
		// Custom maxLen truncation.
		{"black-forest-labs/FLUX.2-klein-4B/flux-2-klein-4b.safetensors", 30, "black-forest-labs-flux-2-klein"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := SanitizePoolName(tt.input, tt.maxLen)
			if got != tt.want {
				t.Errorf("SanitizePoolName(%q, %d) = %q, want %q", tt.input, tt.maxLen, got, tt.want)
			}
		})
	}
}

func TestShortPoolClass(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"critical", "cri"},
		{"standard", "std"},
		{"x", "x"},          // short class returned as-is
		{"longname", "lon"}, // unknown class truncated to 3
	}
	for _, tt := range tests {
		got := shortClass(tt.input)
		if got != tt.want {
			t.Errorf("shortClass(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestComposePoolName(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		class    string
		existing map[string]bool
		want     string
	}{
		{
			name:     "simple",
			base:     "flux1-dev",
			class:    "critical",
			existing: nil,
			want:     "flux1-dev-cri",
		},
		{
			name:     "long base truncated to fit budget",
			base:     "black-forest-labs-flux-2-klein-4b-flux-2-klein-4b-flux-2-klein-4b",
			class:    "critical",
			existing: nil,
			// Budget: 63 - 4 (cfy-) - 1 (-) - 3 (cri) - 3 (collision reserve) = 52
			want: "black-forest-labs-flux-2-klein-4b-flux-2-klein-4b-fl-cri",
		},
		{
			name:     "collision appends -02",
			base:     "flux1-dev",
			class:    "critical",
			existing: map[string]bool{"flux1-dev-cri": true},
			want:     "flux1-dev-02-cri",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ComposePoolName(tt.base, tt.class, tt.existing)
			if got != tt.want {
				t.Errorf("ComposePoolName(%q, %q) = %q, want %q", tt.base, tt.class, got, tt.want)
			}
			// Verify the full k8s resource name fits in 63 chars.
			fullName := "cfy-" + got
			if len(fullName) > 63 {
				t.Errorf("full resource name %q is %d chars, exceeds 63", fullName, len(fullName))
			}
		})
	}
}

func TestComputeSingle(t *testing.T) {
	manifests := testManifests()
	cfg := defaultCfg()

	result := ComputeSingle(manifests, cfg)

	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(result.Pools))
	}

	pool := result.Pools[0]
	if pool.Name != "default" {
		t.Errorf("pool name = %q, want %q", pool.Name, "default")
	}
	if len(pool.Workflows) != 3 {
		t.Errorf("workflows count = %d, want 3", len(pool.Workflows))
	}
	// Max peak VRAM is from wf-flux: 20500.
	if pool.PeakVRAMMib != 20500 {
		t.Errorf("PeakVRAMMib = %d, want 20500", pool.PeakVRAMMib)
	}
	if pool.VRAMSource != "measured-test" {
		t.Errorf("VRAMSource = %q, want %q", pool.VRAMSource, "measured-test")
	}
	if pool.MinReplicas != 1 {
		t.Errorf("MinReplicas = %d, want 1", pool.MinReplicas)
	}
	if pool.MaxReplicas != 1 {
		t.Errorf("MaxReplicas = %d, want 1", pool.MaxReplicas)
	}
	// Should have both unique checkpoints.
	if len(pool.Checkpoints) != 2 {
		t.Errorf("checkpoints count = %d, want 2", len(pool.Checkpoints))
	}
}

func TestComputeSingle_EmptyManifests(t *testing.T) {
	result := ComputeSingle(map[string]*fingerprint.WorkflowManifest{}, defaultCfg())
	if len(result.Pools) != 0 {
		t.Errorf("expected 0 pools for empty manifests, got %d", len(result.Pools))
	}
}

func TestComputeSingle_SkipsUnannotatedWorkflows(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"annotated": {
			Name:        "annotated",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 12000,
			VRAMSource:  "measured-test",
		},
		"unannotated": {
			Name:        "unannotated",
			Checkpoint:  "other.safetensors",
			PeakVRAMMib: 0,
		},
	}
	result := ComputeSingle(manifests, defaultCfg())
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(result.Pools))
	}
	p := result.Pools[0]
	if len(p.Workflows) != 1 || p.Workflows[0] != "annotated" {
		t.Errorf("workflows = %v, want [annotated]", p.Workflows)
	}
	if p.PeakVRAMMib != 12000 {
		t.Errorf("PeakVRAMMib = %d, want 12000", p.PeakVRAMMib)
	}
}

func TestComputeOptimized(t *testing.T) {
	manifests := testManifests()
	cfg := defaultCfg()

	result := ComputeOptimized(manifests, cfg)

	// Two unique checkpoints: flux1-dev.safetensors and sd15.safetensors.
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 pools, got %d", len(result.Pools))
	}

	// Pools are sorted by group key (checkpoint + pool_class). flux1-dev < sd15.
	fluxPool := result.Pools[0]
	sd15Pool := result.Pools[1]

	if fluxPool.Name != "flux1-dev-cri" {
		t.Errorf("flux pool name = %q, want %q", fluxPool.Name, "flux1-dev-cri")
	}
	if len(fluxPool.Workflows) != 2 {
		t.Errorf("flux pool workflows = %d, want 2", len(fluxPool.Workflows))
	}
	// Max peak VRAM in flux group: 20500 (the one with controlnet).
	if fluxPool.PeakVRAMMib != 20500 {
		t.Errorf("flux pool peak VRAM = %d, want 20500", fluxPool.PeakVRAMMib)
	}
	if fluxPool.Checkpoints[0] != "flux1-dev.safetensors" {
		t.Errorf("flux pool checkpoint = %q, want %q", fluxPool.Checkpoints[0], "flux1-dev.safetensors")
	}

	if sd15Pool.Name != "sd15-cri" {
		t.Errorf("sd15 pool name = %q, want %q", sd15Pool.Name, "sd15-cri")
	}
	if len(sd15Pool.Workflows) != 1 {
		t.Errorf("sd15 pool workflows = %d, want 1", len(sd15Pool.Workflows))
	}
	if sd15Pool.PeakVRAMMib != 4000 {
		t.Errorf("sd15 pool peak VRAM = %d, want 4000", sd15Pool.PeakVRAMMib)
	}
}

func TestComputeOptimized_EmptyManifests(t *testing.T) {
	result := ComputeOptimized(map[string]*fingerprint.WorkflowManifest{}, defaultCfg())
	if len(result.Pools) != 0 {
		t.Errorf("expected 0 pools for empty manifests, got %d", len(result.Pools))
	}
}

func TestComputeOptimized_CheckpointOverride(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf": {
			Name:        "wf",
			Checkpoint:  "qwen_image_edit_2511_bf16.safetensors",
			PeakVRAMMib: 47000,
			VRAMSource:  "measured-test",
		},
	}
	cfg := &config.PoolConfig{
		Policy:      "optimized",
		MinReplicas: 1,
		MaxReplicas: 3,
		CheckpointOverrides: map[string]config.CheckpointOverride{
			"qwen_image_edit_2511_bf16.safetensors": {PeakVramMib: 49152},
		},
	}

	result := ComputeOptimized(manifests, cfg)
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(result.Pools))
	}
	p := result.Pools[0]
	if p.PeakVRAMMib != 49152 {
		t.Errorf("PeakVRAMMib = %d, want 49152 (override should raise floor)", p.PeakVRAMMib)
	}
	if p.VRAMSource == "measured-test" {
		t.Errorf("VRAMSource = %q, want a source string indicating override took effect", p.VRAMSource)
	}
}

func TestComputeOptimized_OverrideLowerThanDeclared(t *testing.T) {
	// Override that's LOWER than the workflow-declared value should be
	// ignored — the override only raises the floor, never lowers it.
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf": {
			Name:        "wf",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
		},
	}
	cfg := &config.PoolConfig{
		Policy:      "optimized",
		MinReplicas: 1,
		MaxReplicas: 3,
		CheckpointOverrides: map[string]config.CheckpointOverride{
			"cp.safetensors": {PeakVramMib: 10000},
		},
	}
	result := ComputeOptimized(manifests, cfg)
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(result.Pools))
	}
	if result.Pools[0].PeakVRAMMib != 20000 {
		t.Errorf("PeakVRAMMib = %d, want 20000 (workflow floor), override must not lower", result.Pools[0].PeakVRAMMib)
	}
}

func TestComputeAll(t *testing.T) {
	manifests := testManifests()
	cfg := &config.PoolConfig{
		Policy:      "optimized",
		MinReplicas: 1,
		MaxReplicas: 5,
	}

	resp := ComputeAll(manifests, cfg)

	if resp.ActivePolicy != "optimized" {
		t.Errorf("ActivePolicy = %q, want %q", resp.ActivePolicy, "optimized")
	}
	if len(resp.Workflows) != 3 {
		t.Errorf("Workflows count = %d, want 3", len(resp.Workflows))
	}
	if _, ok := resp.Policies["single"]; !ok {
		t.Error("missing 'single' policy in response")
	}
	if _, ok := resp.Policies["optimized"]; !ok {
		t.Error("missing 'optimized' policy in response")
	}
	if _, ok := resp.Policies["per-workflow"]; !ok {
		t.Error("missing 'per-workflow' policy in response")
	}
	if _, ok := resp.Policies["manual"]; !ok {
		t.Error("missing 'manual' policy in response")
	}

	// Workflow summaries should be sorted.
	if resp.Workflows[0].Name != "wf-flux" {
		t.Errorf("first workflow = %q, want %q", resp.Workflows[0].Name, "wf-flux")
	}
}

func TestComputeAll_NonePolicy(t *testing.T) {
	manifests := testManifests()
	cfg := &config.PoolConfig{
		Policy:      "none",
		MinReplicas: 0,
		MaxReplicas: 0,
	}

	resp := ComputeAll(manifests, cfg)
	if resp.ActivePolicy != "none" {
		t.Errorf("ActivePolicy = %q, want %q", resp.ActivePolicy, "none")
	}
	// Policies should still be computed for advisory purposes.
	if len(resp.Policies["single"].Pools) == 0 {
		t.Error("expected single policy to still be computed")
	}
}

func TestActivePools(t *testing.T) {
	manifests := testManifests()

	tests := []struct {
		policy    string
		wantCount int
	}{
		{"single", 1},
		{"optimized", 2},
		{"per-workflow", 3},
		{"manual", 1}, // all testManifests have no ManualPool → 1 generic pool
		{"none", 0},
	}

	for _, tt := range tests {
		t.Run(tt.policy, func(t *testing.T) {
			cfg := &config.PoolConfig{
				Policy:      tt.policy,
				MinReplicas: 1,
				MaxReplicas: 5,
			}
			pools := ActivePools(manifests, cfg)
			if len(pools) != tt.wantCount {
				t.Errorf("ActivePools(%q) returned %d pools, want %d", tt.policy, len(pools), tt.wantCount)
			}
		})
	}
}

func TestComputeOptimized_PoolClassSplitsCheckpoint(t *testing.T) {
	// Two workflows sharing the same checkpoint but different pool_class
	// values must end up in separate pools.
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-prod": {
			Name:        "wf-prod",
			Checkpoint:  "flux1-dev.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
			PoolClass:   "critical",
		},
		"wf-dev": {
			Name:        "wf-dev",
			Checkpoint:  "flux1-dev.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
			PoolClass:   "standard",
		},
	}
	cfg := defaultCfg()

	result := ComputeOptimized(manifests, cfg)
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 pools (one per pool_class), got %d", len(result.Pools))
	}

	// Sorted by group key: checkpoint + \x00 + pool_class.
	// "flux1-dev.safetensors\x00critical" < "flux1-dev.safetensors\x00standard"
	critPool := result.Pools[0]
	stdPool := result.Pools[1]

	if critPool.Name != "flux1-dev-cri" {
		t.Errorf("critical pool name = %q, want %q", critPool.Name, "flux1-dev-cri")
	}
	if critPool.PoolClass != "critical" {
		t.Errorf("critical pool class = %q, want %q", critPool.PoolClass, "critical")
	}
	if len(critPool.Workflows) != 1 || critPool.Workflows[0] != "wf-prod" {
		t.Errorf("critical pool workflows = %v, want [wf-prod]", critPool.Workflows)
	}

	if stdPool.Name != "flux1-dev-std" {
		t.Errorf("standard pool name = %q, want %q", stdPool.Name, "flux1-dev-std")
	}
	if stdPool.PoolClass != "standard" {
		t.Errorf("standard pool class = %q, want %q", stdPool.PoolClass, "standard")
	}
	if len(stdPool.Workflows) != 1 || stdPool.Workflows[0] != "wf-dev" {
		t.Errorf("standard pool workflows = %v, want [wf-dev]", stdPool.Workflows)
	}
}

func TestComputeOptimized_DefaultPoolClass(t *testing.T) {
	// Workflows with empty PoolClass should default to "critical" grouping.
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-explicit": {
			Name:        "wf-explicit",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			PoolClass:   "critical",
		},
		"wf-default": {
			Name:        "wf-default",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 12000,
			VRAMSource:  "measured-test",
			PoolClass:   "", // should default to critical
		},
	}
	cfg := defaultCfg()

	result := ComputeOptimized(manifests, cfg)
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool (both default to critical), got %d", len(result.Pools))
	}
	p := result.Pools[0]
	if len(p.Workflows) != 2 {
		t.Errorf("workflows = %d, want 2 (both in same pool)", len(p.Workflows))
	}
	if p.PoolClass != "critical" {
		t.Errorf("pool class = %q, want %q", p.PoolClass, "critical")
	}
}

func TestComputeOptimized_PoolClassReplicas(t *testing.T) {
	// Verify that per-pool-class replica defaults are applied.
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-prod": {
			Name:        "wf-prod",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
			PoolClass:   "critical",
		},
		"wf-dev": {
			Name:        "wf-dev",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
			PoolClass:   "standard",
		},
	}
	cfg := &config.PoolConfig{
		Policy:      "optimized",
		MinReplicas: 3,
		MaxReplicas: 6,
		PoolClassDefaults: map[string]config.PoolClassDefaults{
			"critical": {Replicas: 2},
			"standard": {Replicas: 1},
		},
	}

	result := ComputeOptimized(manifests, cfg)
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 pools, got %d", len(result.Pools))
	}

	for _, p := range result.Pools {
		switch p.PoolClass {
		case "critical":
			if p.MinReplicas != 2 || p.MaxReplicas != 2 {
				t.Errorf("critical pool: replicas min=%d max=%d, want 2/2", p.MinReplicas, p.MaxReplicas)
			}
		case "standard":
			if p.MinReplicas != 1 || p.MaxReplicas != 1 {
				t.Errorf("standard pool: replicas min=%d max=%d, want 1/1", p.MinReplicas, p.MaxReplicas)
			}
		default:
			t.Errorf("unexpected pool class %q", p.PoolClass)
		}
	}
}

func TestComputeOptimized_NoCheckpoint(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-nockpt": {
			Name:            "wf-nockpt",
			Checkpoint:      "",
			SecondaryModels: []string{},
			PeakVRAMMib:     4000,
			VRAMSource:      "measured-test",
		},
	}
	cfg := defaultCfg()

	result := ComputeOptimized(manifests, cfg)
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(result.Pools))
	}
	// Empty checkpoint becomes "unknown", pool_class defaults to "critical".
	if result.Pools[0].Name != "unknown-cri" {
		t.Errorf("pool name = %q, want %q", result.Pools[0].Name, "unknown-cri")
	}
}

// --- per-workflow policy tests ---

func TestComputePerWorkflow(t *testing.T) {
	manifests := testManifests()
	cfg := defaultCfg()

	result := ComputePerWorkflow(manifests, cfg)

	if len(result.Pools) != 3 {
		t.Fatalf("expected 3 pools (one per workflow), got %d", len(result.Pools))
	}

	// Pools are sorted by name. SanitizePoolName(wf-flux) = "wf-flux",
	// SanitizePoolName(wf-flux-simple) = "wf-flux-simple",
	// SanitizePoolName(wf-sd15) = "wf-sd15".
	if result.Pools[0].Name != "wf-flux-cri" {
		t.Errorf("pool[0] name = %q, want %q", result.Pools[0].Name, "wf-flux-cri")
	}
	if result.Pools[1].Name != "wf-flux-simple-cri" {
		t.Errorf("pool[1] name = %q, want %q", result.Pools[1].Name, "wf-flux-simple-cri")
	}
	if result.Pools[2].Name != "wf-sd15-cri" {
		t.Errorf("pool[2] name = %q, want %q", result.Pools[2].Name, "wf-sd15-cri")
	}

	// Each pool has exactly 1 workflow.
	for _, p := range result.Pools {
		if len(p.Workflows) != 1 {
			t.Errorf("pool %q has %d workflows, want 1", p.Name, len(p.Workflows))
		}
	}

	// PeakVRAMMib matches individual workflow values.
	if result.Pools[0].PeakVRAMMib != 20500 { // wf-flux
		t.Errorf("wf-flux pool peak VRAM = %d, want 20500", result.Pools[0].PeakVRAMMib)
	}
	if result.Pools[2].PeakVRAMMib != 4000 { // wf-sd15
		t.Errorf("wf-sd15 pool peak VRAM = %d, want 4000", result.Pools[2].PeakVRAMMib)
	}
}

func TestComputePerWorkflow_EmptyManifests(t *testing.T) {
	result := ComputePerWorkflow(map[string]*fingerprint.WorkflowManifest{}, defaultCfg())
	if len(result.Pools) != 0 {
		t.Errorf("expected 0 pools for empty manifests, got %d", len(result.Pools))
	}
}

func TestComputePerWorkflow_SkipsUnannotated(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"annotated": {
			Name:        "annotated",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 12000,
			VRAMSource:  "measured-test",
		},
		"unannotated": {
			Name:        "unannotated",
			Checkpoint:  "other.safetensors",
			PeakVRAMMib: 0,
		},
	}
	result := ComputePerWorkflow(manifests, defaultCfg())
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(result.Pools))
	}
	if result.Pools[0].Workflows[0] != "annotated" {
		t.Errorf("workflow = %q, want %q", result.Pools[0].Workflows[0], "annotated")
	}
}

func TestComputePerWorkflow_PoolClassInName(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-prod": {
			Name:        "wf-prod",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
			PoolClass:   "critical",
		},
		"wf-dev": {
			Name:        "wf-dev",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 20000,
			VRAMSource:  "measured-test",
			PoolClass:   "standard",
		},
	}
	result := ComputePerWorkflow(manifests, defaultCfg())
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 pools, got %d", len(result.Pools))
	}
	if result.Pools[0].Name != "wf-dev-std" {
		t.Errorf("pool[0] name = %q, want %q", result.Pools[0].Name, "wf-dev-std")
	}
	if result.Pools[1].Name != "wf-prod-cri" {
		t.Errorf("pool[1] name = %q, want %q", result.Pools[1].Name, "wf-prod-cri")
	}
}

// --- manual policy tests ---

func TestComputeManual_AssignedPools(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-a": {
			Name:        "wf-a",
			Checkpoint:  "cp1.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			ManualPool:  "fast-pool",
		},
		"wf-b": {
			Name:        "wf-b",
			Checkpoint:  "cp1.safetensors",
			PeakVRAMMib: 15000,
			VRAMSource:  "measured-test",
			ManualPool:  "fast-pool",
		},
		"wf-c": {
			Name:        "wf-c",
			Checkpoint:  "cp2.safetensors",
			PeakVRAMMib: 8000,
			VRAMSource:  "measured-test",
			ManualPool:  "slow-pool",
		},
	}
	result, err := ComputeManual(manifests, defaultCfg())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 pools, got %d", len(result.Pools))
	}

	// Sorted by group key: fast-pool < slow-pool.
	fastPool := result.Pools[0]
	slowPool := result.Pools[1]

	if fastPool.Name != "fast-pool-cri" {
		t.Errorf("fast pool name = %q, want %q", fastPool.Name, "fast-pool-cri")
	}
	if len(fastPool.Workflows) != 2 {
		t.Errorf("fast pool workflows = %d, want 2", len(fastPool.Workflows))
	}
	if fastPool.PeakVRAMMib != 15000 {
		t.Errorf("fast pool peak VRAM = %d, want 15000 (max of group)", fastPool.PeakVRAMMib)
	}

	if slowPool.Name != "slow-pool-cri" {
		t.Errorf("slow pool name = %q, want %q", slowPool.Name, "slow-pool-cri")
	}
	if len(slowPool.Workflows) != 1 {
		t.Errorf("slow pool workflows = %d, want 1", len(slowPool.Workflows))
	}
}

func TestComputeManual_UnassignedFallback(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-a": {
			Name:        "wf-a",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			ManualPool:  "", // unassigned
		},
		"wf-b": {
			Name:        "wf-b",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 12000,
			VRAMSource:  "measured-test",
			// ManualPool not set → empty
		},
	}
	result, err := ComputeManual(manifests, defaultCfg())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Pools) != 1 {
		t.Fatalf("expected 1 generic pool, got %d", len(result.Pools))
	}
	if result.Pools[0].Name != "generic-cri" {
		t.Errorf("pool name = %q, want %q", result.Pools[0].Name, "generic-cri")
	}
	if len(result.Pools[0].Workflows) != 2 {
		t.Errorf("workflows = %d, want 2", len(result.Pools[0].Workflows))
	}
}

func TestComputeManual_MixedAssigned(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-assigned": {
			Name:        "wf-assigned",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			ManualPool:  "my-pool",
		},
		"wf-unassigned": {
			Name:        "wf-unassigned",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 12000,
			VRAMSource:  "measured-test",
			ManualPool:  "",
		},
	}
	result, err := ComputeManual(manifests, defaultCfg())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 pools (assigned + generic), got %d", len(result.Pools))
	}
}

func TestComputeManual_EmptyManifests(t *testing.T) {
	result, err := ComputeManual(map[string]*fingerprint.WorkflowManifest{}, defaultCfg())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Pools) != 0 {
		t.Errorf("expected 0 pools for empty manifests, got %d", len(result.Pools))
	}
}

func TestComputeManual_MixedPoolClassError(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-crit": {
			Name:        "wf-crit",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			PoolClass:   "critical",
			ManualPool:  "shared-pool",
		},
		"wf-std": {
			Name:        "wf-std",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			PoolClass:   "standard",
			ManualPool:  "shared-pool",
		},
	}
	_, err := ComputeManual(manifests, defaultCfg())
	if err == nil {
		t.Fatal("expected error for mixed pool_class in same named pool")
	}
}

func TestComputeManual_GenericPerPoolClass(t *testing.T) {
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf-crit": {
			Name:        "wf-crit",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			PoolClass:   "critical",
		},
		"wf-std": {
			Name:        "wf-std",
			Checkpoint:  "cp.safetensors",
			PeakVRAMMib: 10000,
			VRAMSource:  "measured-test",
			PoolClass:   "standard",
		},
	}
	result, err := ComputeManual(manifests, defaultCfg())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Unassigned workflows with different pool_class get separate generic pools.
	if len(result.Pools) != 2 {
		t.Fatalf("expected 2 generic pools (one per pool_class), got %d", len(result.Pools))
	}
	if result.Pools[0].Name != "generic-cri" {
		t.Errorf("pool[0] name = %q, want %q", result.Pools[0].Name, "generic-cri")
	}
	if result.Pools[1].Name != "generic-std" {
		t.Errorf("pool[1] name = %q, want %q", result.Pools[1].Name, "generic-std")
	}
}
