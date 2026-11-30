// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package pool

// PoolSpec describes a single compute pool and its resource requirements.
//
// Per tcluster design doc 015, VRAM requirements come from operator-declared workflow
// metadata (peak_vram_mib) rather than a static heuristic. PeakVRAMMib is the
// authoritative input to the dispatcher's nodeAffinity — the pool lands on
// whichever GPU node has at least this much free VRAM, regardless of card
// architecture. The old GPUTier / VRAMEstMB fields were removed along with
// the estimator and resourcesForTier() helper.
type PoolSpec struct {
	Name        string   `json:"name"`
	Checkpoints []string `json:"checkpoints"`
	Workflows   []string `json:"workflows"`
	// PeakVRAMMib is the maximum peak VRAM (MiB) across all workflows in
	// this pool, taken from each workflow's resources.peak_vram_mib meta
	// field (or from checkpointOverrides in pool-config.yaml, whichever is
	// larger). This drives the hard nodeAffinity filter.
	PeakVRAMMib int `json:"peak_vram_mib"`
	// VRAMSource is a free-text provenance marker describing where
	// PeakVRAMMib came from — e.g., "measured-2026-04-12",
	// "estimate-pending-measurement", "envvar-fallback:46000",
	// "checkpoint-override". Used by the advisor for audit/debug only.
	VRAMSource     string `json:"vram_source"`
	PoolClass      string `json:"pool_class"`
	WarmupWorkflow string `json:"warmup_workflow,omitempty"`
	MinReplicas    int32  `json:"min_replicas"`
	MaxReplicas    int32  `json:"max_replicas"`
}

// PolicyResult holds the pool layout produced by a single policy.
type PolicyResult struct {
	Pools []PoolSpec `json:"pools"`
}

// AdvisorResponse is the full output of ComputeAll, containing all policies
// and the currently active one.
type AdvisorResponse struct {
	ActivePolicy string                  `json:"active_policy"`
	Workflows    []WorkflowSummary       `json:"workflows"`
	Policies     map[string]PolicyResult `json:"policies"`
}

// WorkflowSummary provides a high-level overview of a workflow for the advisor
// response.
type WorkflowSummary struct {
	Name        string `json:"name"`
	Checkpoint  string `json:"checkpoint"`
	PeakVRAMMib int    `json:"peak_vram_mib"`
	VRAMSource  string `json:"vram_source"`
	PoolClass   string `json:"pool_class"`
	ManualPool  string `json:"manual_pool,omitempty"`
}
