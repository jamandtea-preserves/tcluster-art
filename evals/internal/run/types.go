// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package run implements the multi-provider sweep orchestrator: it ties
// together the backends, the sweep config, local/S3/MLflow storage and
// the HTML report.
//
// A Run is one execution of a sweep: an eval set crossed with a provider
// list crossed with a seed list produces a set of Cells, each of which
// generates one output via exactly one backend.
package run

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Run is the run-level metadata persisted at <output_dir>/<run_id>/run.yaml.
type Run struct {
	ID               string         `yaml:"id" json:"id"`
	SweepName        string         `yaml:"sweep_name" json:"sweep_name"`
	SweepDescription string         `yaml:"sweep_description,omitempty" json:"sweep_description,omitempty"`
	SweepConfigSHA   string         `yaml:"sweep_config_sha" json:"sweep_config_sha"`
	EvalSetID        string         `yaml:"eval_set_id" json:"eval_set_id"`
	EvalSetVersion   int            `yaml:"eval_set_version" json:"eval_set_version"`
	StartedAt        time.Time      `yaml:"started_at" json:"started_at"`
	CompletedAt      time.Time      `yaml:"completed_at,omitempty" json:"completed_at,omitempty"`
	HarnessSHA       string         `yaml:"harness_sha" json:"harness_sha"`
	MLflowExperiment string         `yaml:"mlflow_experiment,omitempty" json:"mlflow_experiment,omitempty"`
	MLflowParentRun  string         `yaml:"mlflow_parent_run,omitempty" json:"mlflow_parent_run,omitempty"`
	Providers        []ProviderSpec `yaml:"providers" json:"providers"`
	Seeds            []int64        `yaml:"seeds,omitempty" json:"seeds,omitempty"`
	Stats            RunStats       `yaml:"stats" json:"stats"`
}

// ProviderSpec records what was configured for one column of the run.
// Same shape persisted to run.yaml and the report.
type ProviderSpec struct {
	ID        string `yaml:"id" json:"id"`
	Type      string `yaml:"type" json:"type"`
	Label     string `yaml:"label" json:"label"`
	Fake      bool   `yaml:"fake,omitempty" json:"fake,omitempty"`
	BlockHash string `yaml:"block_hash" json:"block_hash"`
	Params    any    `yaml:"params,omitempty" json:"params,omitempty"`
}

// RunStats is the run-level tally, finalized at run completion.
type RunStats struct {
	Cells     int `yaml:"cells" json:"cells"`
	Completed int `yaml:"completed" json:"completed"`
	Cached    int `yaml:"cached" json:"cached"`
	Failed    int `yaml:"failed" json:"failed"`
	Skipped   int `yaml:"skipped" json:"skipped"`
}

// Cell is one (entry × provider × seed) unit. Its ID is a
// deterministic hash of its inputs so re-runs deduplicate.
type Cell struct {
	ID            string         `yaml:"id" json:"id"`
	RunID         string         `yaml:"run_id" json:"run_id"`
	EntryID       string         `yaml:"entry_id" json:"entry_id"`
	EntryDigest   string         `yaml:"entry_digest,omitempty" json:"entry_digest,omitempty"`
	ProviderID    string         `yaml:"provider_id" json:"provider_id"`
	ProviderType  string         `yaml:"provider_type,omitempty" json:"provider_type,omitempty"`
	ProviderLabel string         `yaml:"provider_label" json:"provider_label"`
	Seed          *int64         `yaml:"seed,omitempty" json:"seed,omitempty"`
	Status        CellStatus     `yaml:"status" json:"status"`
	SkipReason    string         `yaml:"skip_reason,omitempty" json:"skip_reason,omitempty"`
	Error         string         `yaml:"error,omitempty" json:"error,omitempty"`
	ProviderJobID string         `yaml:"provider_job_id,omitempty" json:"provider_job_id,omitempty"`
	OutputSHA256  string         `yaml:"output_sha256,omitempty" json:"output_sha256,omitempty"`
	OutputPath    string         `yaml:"output_path,omitempty" json:"output_path,omitempty"`
	SubmittedAt   time.Time      `yaml:"submitted_at,omitempty" json:"submitted_at,omitempty"`
	CompletedAt   time.Time      `yaml:"completed_at,omitempty" json:"completed_at,omitempty"`
	LatencyMS     int64          `yaml:"latency_ms,omitempty" json:"latency_ms,omitempty"`
	MLflowRunID   string         `yaml:"mlflow_run_id,omitempty" json:"mlflow_run_id,omitempty"`
	Metadata      map[string]any `yaml:"metadata,omitempty" json:"metadata,omitempty"`
}

// CellStatus captures the lifecycle of a single cell.
type CellStatus string

const (
	CellPending   CellStatus = "pending"
	CellRunning   CellStatus = "running"
	CellCompleted CellStatus = "completed"
	CellCached    CellStatus = "cached"
	CellFailed    CellStatus = "failed"
	CellSkipped   CellStatus = "skipped"
)

// ComputeCellID returns the deterministic cell identifier. Same inputs,
// same ID, so a later run of the same sweep finds its own prior cells
// (in the local run store, or through MLflow tags) and reuses them.
//
// The ID covers: the eval set (ID and version), the entry (ID and a
// digest of its generation-relevant content, see entry.Entry.Digest),
// the provider block (its ID and a hash of its type and decoded
// params), and the seed. It deliberately leaves out the provider label
// (a display caption) and anything about the target server.
//
// Known limitation: the deployed workflow's version on the server is
// not part of the ID, because it is only known after submission. A
// workflow redeploy under an unchanged sweep therefore reads as a cache
// hit against the prior outputs. Run with --no-cache, change the
// provider id, or bump the eval set version to force regeneration.
func ComputeCellID(evalSetID string, evalSetVersion int, entryID, entryDigest, providerID, providerBlockHash string, seed *int64) string {
	h := sha256.New()
	canonical := struct {
		EvalSetID         string `json:"eval_set_id"`
		EvalSetVersion    int    `json:"eval_set_version"`
		EntryID           string `json:"entry_id"`
		EntryDigest       string `json:"entry_digest"`
		ProviderID        string `json:"provider_id"`
		ProviderBlockHash string `json:"provider_block_hash"`
		Seed              *int64 `json:"seed"`
	}{evalSetID, evalSetVersion, entryID, entryDigest, providerID, providerBlockHash, seed}
	// Struct field order is fixed, so the JSON is canonical.
	enc, _ := json.Marshal(canonical)
	_, _ = h.Write(enc)
	return hex.EncodeToString(h.Sum(nil))
}

// HashProviderBlock returns a stable hash of a provider block's type,
// fake flag and decoded params, for inclusion in cell IDs. Hashing the
// decoded params (not the YAML text) ignores formatting-only edits;
// encoding/json sorts map keys, so map-valued params hash
// deterministically. The fake flag is part of the hash so a dry run's
// outputs are never served as cache hits for a live run.
func HashProviderBlock(providerType string, fake bool, params any) (string, error) {
	b, err := json.Marshal(struct {
		Type   string `json:"type"`
		Fake   bool   `json:"fake,omitempty"`
		Params any    `json:"params"`
	}{providerType, fake, params})
	if err != nil {
		return "", fmt.Errorf("hash provider block: %w", err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
