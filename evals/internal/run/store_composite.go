// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"errors"
	"log/slog"
)

// S3URIProvider is an optional capability some stores implement.
// Used by the Tracker to record output.s3_uri on cell runs when S3
// is part of the storage chain. LocalStore does not implement it.
type S3URIProvider interface {
	S3URIForCellOutput(runID, cellID string) string
	// S3URIForRun returns the s3:// URI of a run's directory.
	S3URIForRun(runID string) string
}

// CompositeStore writes every operation to a local scratch store
// first (required) and then mirrors it to an S3 store (best-effort).
// Reads try local first, falling back to S3, and back-fill the local
// copy on fallback so later reads skip the network.
//
// Semantics:
//   - Local writes that fail abort the operation; those bytes are
//     the source of truth for the in-flight run.
//   - S3 writes that fail log a warning and are swallowed; the run
//     is still durable in local scratch. Failed uploads are not
//     tracked; a later run of the same sweep writes them again.
type CompositeStore struct {
	local  *LocalStore
	s3     *S3Store
	logger *slog.Logger
}

// NewCompositeStore constructs a dual-write store. Both stores are
// required: for local-only use LocalStore directly; for S3-only use
// S3Store.
func NewCompositeStore(local *LocalStore, s3 *S3Store, logger *slog.Logger) *CompositeStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &CompositeStore{local: local, s3: s3, logger: logger}
}

func (c *CompositeStore) CreateRun(run *Run) error {
	if err := c.local.CreateRun(run); err != nil {
		return err
	}
	if err := c.s3.CreateRun(run); err != nil {
		c.logger.Warn("s3: create run failed (non-fatal; local write succeeded)",
			"run_id", run.ID, "error", err)
	}
	return nil
}

func (c *CompositeStore) UpdateRun(run *Run) error {
	if err := c.local.UpdateRun(run); err != nil {
		return err
	}
	if err := c.s3.UpdateRun(run); err != nil {
		c.logger.Warn("s3: update run failed (non-fatal; local write succeeded)",
			"run_id", run.ID, "error", err)
	}
	return nil
}

func (c *CompositeStore) ReadRun(runID string) (*Run, error) {
	run, err := c.local.ReadRun(runID)
	if err == nil {
		return run, nil
	}
	// Local miss: try S3, and back-fill local on hit so subsequent
	// reads are fast.
	run, s3err := c.s3.ReadRun(runID)
	if s3err != nil {
		return nil, errors.Join(err, s3err)
	}
	if writeErr := c.local.CreateRun(run); writeErr != nil {
		c.logger.Warn("composite: backfill local run.yaml failed (non-fatal)",
			"run_id", runID, "error", writeErr)
	}
	return run, nil
}

func (c *CompositeStore) WriteCell(runID string, cell *Cell, output []byte) error {
	if err := c.local.WriteCell(runID, cell, output); err != nil {
		return err
	}
	if err := c.s3.WriteCell(runID, cell, output); err != nil {
		c.logger.Warn("s3: write cell failed (non-fatal; local write succeeded)",
			"run_id", runID, "cell_id", cell.ID[:12], "error", err)
	}
	return nil
}

func (c *CompositeStore) ReadCell(runID, cellID string) (*Cell, error) {
	cell, err := c.local.ReadCell(runID, cellID)
	if err == nil {
		return cell, nil
	}
	cell, s3err := c.s3.ReadCell(runID, cellID)
	if s3err != nil {
		return nil, errors.Join(err, s3err)
	}
	// Don't back-fill local meta on a cold read: the runner's own
	// WriteCell handles local persistence during a run, and meta pulled
	// from another machine should not land in local scratch.
	return cell, nil
}

func (c *CompositeStore) ReadCellOutput(runID, cellID string) ([]byte, error) {
	data, err := c.local.ReadCellOutput(runID, cellID)
	if err == nil {
		return data, nil
	}
	data, s3err := c.s3.ReadCellOutput(runID, cellID)
	if s3err != nil {
		return nil, errors.Join(err, s3err)
	}
	// Backfill local scratch so later cache-hit paths on the same
	// machine don't re-fetch from S3.
	if writeErr := c.local.writeCellOutputOnly(runID, cellID, data); writeErr != nil {
		c.logger.Warn("composite: backfill local output.png failed (non-fatal)",
			"run_id", runID, "cell_id", cellID[:12], "error", writeErr)
	}
	return data, nil
}

func (c *CompositeStore) ListCells(runID string) ([]*Cell, error) {
	// Prefer local; fall back to S3 only when local returns nothing
	// (typical: first-ever read on a different machine).
	cells, err := c.local.ListCells(runID)
	if err == nil && len(cells) > 0 {
		return cells, nil
	}
	s3cells, s3err := c.s3.ListCells(runID)
	if s3err != nil {
		if err != nil {
			return nil, errors.Join(err, s3err)
		}
		return nil, s3err
	}
	return s3cells, nil
}

func (c *CompositeStore) ListRuns() ([]string, error) {
	// Merge local + S3; dedupe and sort. A user has runs in both
	// places in a steady state (local scratch from recent work, S3
	// for older runs or runs from other machines).
	local, _ := c.local.ListRuns()
	s3, _ := c.s3.ListRuns()
	seen := make(map[string]struct{}, len(local)+len(s3))
	for _, id := range local {
		seen[id] = struct{}{}
	}
	for _, id := range s3 {
		seen[id] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sortStrings(out)
	return out, nil
}

// RunDir returns the local path. The tracker uses this to build
// absolute file paths for output.local_path. The S3 equivalent is
// surfaced through S3URIForCellOutput so MLflow params can carry
// both.
func (c *CompositeStore) RunDir(runID string) string {
	return c.local.RunDir(runID)
}

// Root returns the local root (same rationale as RunDir).
func (c *CompositeStore) Root() string { return c.local.Root() }

// S3URIForCellOutput delegates to the S3 child store. Satisfies
// S3URIProvider so the Tracker can discover and log output.s3_uri.
func (c *CompositeStore) S3URIForCellOutput(runID, cellID string) string {
	return c.s3.S3URIForCellOutput(runID, cellID)
}

// S3URIForRun delegates to the S3 child store.
func (c *CompositeStore) S3URIForRun(runID string) string {
	return c.s3.S3URIForRun(runID)
}

// FindCompletedCell searches the local scratch store only.
func (c *CompositeStore) FindCompletedCell(cellID string) (string, *Cell, bool) {
	return c.local.FindCompletedCell(cellID)
}

// sortStrings is a small insertion sort; run and label lists are short.
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		j := i
		for j > 0 && s[j-1] > s[j] {
			s[j-1], s[j] = s[j], s[j-1]
			j--
		}
	}
}
