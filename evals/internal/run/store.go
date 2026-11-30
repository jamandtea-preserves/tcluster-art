// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"gopkg.in/yaml.v3"
)

// Store persists run-level metadata, per-cell metadata, and the
// generated output bytes. LocalStore, S3Store and CompositeStore (local
// plus an S3 mirror) implement it.
//
// Layout (rooted at the local runs directory, or the --store S3 prefix):
//
//	<root>/
//	  <run-id>/
//	    run.yaml
//	    run.log
//	    cells/<cell-id>/
//	      meta.yaml
//	      output.png
//	      input.png          (when the entry had an input image)
//	    report/
//	      report.html        (self-contained, images inlined)
//	      report_thin.html   (MLflow artifact URLs; only with MLflow)
//	      report.txt
//	      cells_summary.json
type Store interface {
	CreateRun(run *Run) error
	UpdateRun(run *Run) error
	ReadRun(runID string) (*Run, error)

	WriteCell(runID string, cell *Cell, output []byte) error
	ReadCell(runID, cellID string) (*Cell, error)
	ReadCellOutput(runID, cellID string) ([]byte, error)
	ListCells(runID string) ([]*Cell, error)

	ListRuns() ([]string, error)
	RunDir(runID string) string

	// Root returns the store's base directory (or an identifier like
	// an s3:// prefix). Used by consumers that need to resolve
	// absolute paths to cell artifacts, e.g., the MLflow tracker.
	Root() string
}

// LocalStore implements Store on the local filesystem.
type LocalStore struct {
	root string
}

// NewLocalStore rooted at dir.
func NewLocalStore(root string) *LocalStore {
	return &LocalStore{root: root}
}

func (s *LocalStore) CreateRun(run *Run) error {
	return writeYAML(filepath.Join(s.root, run.ID, "run.yaml"), run)
}

func (s *LocalStore) UpdateRun(run *Run) error {
	return writeYAML(filepath.Join(s.root, run.ID, "run.yaml"), run)
}

func (s *LocalStore) ReadRun(runID string) (*Run, error) {
	var run Run
	if err := readYAML(filepath.Join(s.root, runID, "run.yaml"), &run); err != nil {
		return nil, err
	}
	return &run, nil
}

func (s *LocalStore) WriteCell(runID string, cell *Cell, output []byte) error {
	dir := filepath.Join(s.root, runID, "cells", cell.ID)
	if err := writeYAML(filepath.Join(dir, "meta.yaml"), cell); err != nil {
		return err
	}
	if len(output) > 0 {
		if err := writeFile(filepath.Join(dir, "output.png"), output); err != nil {
			return fmt.Errorf("write cell output: %w", err)
		}
	}
	return nil
}

func (s *LocalStore) ReadCell(runID, cellID string) (*Cell, error) {
	var cell Cell
	if err := readYAML(filepath.Join(s.root, runID, "cells", cellID, "meta.yaml"), &cell); err != nil {
		return nil, err
	}
	return &cell, nil
}

func (s *LocalStore) ReadCellOutput(runID, cellID string) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.root, runID, "cells", cellID, "output.png"))
}

// writeCellOutputOnly writes bytes to the cell's output.png without
// touching meta.yaml. Used by CompositeStore to back-fill local
// scratch from an S3 read without overwriting a cell's metadata.
func (s *LocalStore) writeCellOutputOnly(runID, cellID string, data []byte) error {
	return writeFile(filepath.Join(s.root, runID, "cells", cellID, "output.png"), data)
}

func (s *LocalStore) ListCells(runID string) ([]*Cell, error) {
	cellsDir := filepath.Join(s.root, runID, "cells")
	ids, err := listDirs(cellsDir)
	if err != nil {
		return nil, err
	}
	cells := make([]*Cell, 0, len(ids))
	for _, id := range ids {
		c, err := s.ReadCell(runID, id)
		if err != nil {
			// Skip broken cells rather than aborting the listing; the
			// report tolerates partial runs.
			continue
		}
		cells = append(cells, c)
	}
	return cells, nil
}

// CellFinder is implemented by stores that can find a prior completed
// cell by ID across all runs: the local cache.
type CellFinder interface {
	// FindCompletedCell returns the most recent run holding a completed
	// (or cached) cell with this ID and an output.png.
	FindCompletedCell(cellID string) (runID string, cell *Cell, ok bool)
}

// FindCompletedCell scans run directories, newest run ID first.
func (s *LocalStore) FindCompletedCell(cellID string) (string, *Cell, bool) {
	runs, err := listDirs(s.root)
	if err != nil {
		return "", nil, false
	}
	for i := len(runs) - 1; i >= 0; i-- {
		runID := runs[i]
		dir := filepath.Join(s.root, runID, "cells", cellID)
		if _, err := os.Stat(filepath.Join(dir, "output.png")); err != nil {
			continue
		}
		cell, err := s.ReadCell(runID, cellID)
		if err != nil {
			continue
		}
		if cell.Status == CellCompleted || cell.Status == CellCached {
			return runID, cell, true
		}
	}
	return "", nil, false
}

func (s *LocalStore) ListRuns() ([]string, error) {
	return listDirs(s.root)
}

func (s *LocalStore) RunDir(runID string) string {
	return filepath.Join(s.root, runID)
}

func (s *LocalStore) Root() string { return s.root }

// Filesystem helpers, small enough to keep here rather than depend on
// internal/store.

func writeYAML(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func readYAML(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, v)
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func listDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}
