// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package fingerprint

// ModelRole classifies how a model contributes to pool decisions.
type ModelRole string

const (
	// RolePrimary marks a model that determines the pool key (checkpoint, UNET).
	RolePrimary ModelRole = "primary"
	// RoleSecondary marks a VRAM-additive model (ControlNet, VAE, etc.).
	RoleSecondary ModelRole = "secondary"
	// RoleTransparent marks a model ignored for pooling (LoRA).
	RoleTransparent ModelRole = "transparent"
)

// ModelRef captures a single model reference extracted from a workflow node.
type ModelRef struct {
	ClassType string    `json:"class_type"`
	FileName  string    `json:"file_name"`
	Role      ModelRole `json:"role"`
}

// WorkflowManifest is the analysis result of a single workflow JSON plus
// its sibling *.meta.json file.
//
// Per tcluster design doc 015, VRAM comes from the operator-declared peak_vram_mib
// meta field, not from a heuristic estimator. PeakVRAMMib carries that
// authoritative value; VRAMSource is the free-text provenance marker from
// the meta file ("measured-2026-04-12", "estimate-pending-measurement", etc.).
// A workflow without peak_vram_mib has PeakVRAMMib == 0 and is excluded
// from pool generation (see pool.ActivePools and TC-015-10's 503 error).
type WorkflowManifest struct {
	Name            string   `json:"workflow"`
	Checkpoint      string   `json:"checkpoint"`
	SecondaryModels []string `json:"secondary_models"`
	Loras           []string `json:"loras"`
	PeakVRAMMib     int      `json:"peak_vram_mib"`
	VRAMSource      string   `json:"vram_source"`
	PoolClass       string   `json:"pool_class"`
	Pool            string   `json:"pool"`
	// ManualPool is the operator-assigned pool name from .meta.json
	// resources.pool, injected at startup / hot-reload. Used only by
	// the "manual" pool policy. Empty means "unassigned" (goes to
	// fallback). Distinct from Pool which is the fingerprinter's
	// checkpoint-derived value.
	ManualPool string     `json:"manual_pool,omitempty"`
	Sha256     string     `json:"sha256"`
	AllModels  []ModelRef `json:"-"`
}
