// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/run"
)

func TestCompositeStoreDualWrite(t *testing.T) {
	tmp := t.TempDir()
	fake := newFakeS3()
	local := run.NewLocalStore(tmp)
	s3store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")
	comp := run.NewCompositeStore(local, s3store, nil)

	r := &run.Run{ID: "r1", SweepName: "smoke", EvalSetID: "set-1", EvalSetVersion: 1}
	if err := comp.CreateRun(r); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Local file exists.
	if _, err := os.Stat(filepath.Join(tmp, "r1", "run.yaml")); err != nil {
		t.Errorf("local run.yaml missing: %v", err)
	}
	// S3 object exists.
	if _, ok := fake.objects["bkt/runs/r1/run.yaml"]; !ok {
		t.Errorf("s3 run.yaml missing; have: %v", objectKeys(fake))
	}
}

func TestCompositeStoreWriteCellDualWrite(t *testing.T) {
	tmp := t.TempDir()
	fake := newFakeS3()
	local := run.NewLocalStore(tmp)
	s3store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")
	comp := run.NewCompositeStore(local, s3store, nil)

	// Parent run first (WriteCell writes into its dir).
	_ = comp.CreateRun(&run.Run{ID: "r1", EvalSetID: "set-1", EvalSetVersion: 1})

	cell := &run.Cell{ID: "cid-xyz", RunID: "r1", EntryID: "e1", ProviderLabel: "p1", Status: run.CellCompleted}
	png := []byte("fake-png-bytes")
	if err := comp.WriteCell("r1", cell, png); err != nil {
		t.Fatalf("WriteCell: %v", err)
	}

	if _, err := os.Stat(filepath.Join(tmp, "r1", "cells", "cid-xyz", "output.png")); err != nil {
		t.Errorf("local output.png missing: %v", err)
	}
	if string(fake.objects["bkt/runs/r1/cells/cid-xyz/output.png"]) != "fake-png-bytes" {
		t.Errorf("s3 output.png missing or mismatched; have: %v", objectKeys(fake))
	}
}

func TestCompositeStoreReadFallbackToS3(t *testing.T) {
	tmp := t.TempDir()
	fake := newFakeS3()
	local := run.NewLocalStore(tmp)
	s3store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")
	comp := run.NewCompositeStore(local, s3store, nil)

	// Seed only S3 (simulates the "another machine" scenario where
	// this machine never ran the original).
	r := &run.Run{ID: "r-remote", SweepName: "remote-sweep", EvalSetID: "set-1", EvalSetVersion: 1}
	if err := s3store.CreateRun(r); err != nil {
		t.Fatalf("seed s3 run: %v", err)
	}
	cell := &run.Cell{ID: "cid", RunID: "r-remote", EntryID: "e1", ProviderLabel: "p1", Status: run.CellCompleted}
	if err := s3store.WriteCell("r-remote", cell, []byte("remote-bytes")); err != nil {
		t.Fatalf("seed s3 cell: %v", err)
	}

	// Read via composite; should fall back to S3 and back-fill local.
	gotRun, err := comp.ReadRun("r-remote")
	if err != nil {
		t.Fatalf("composite ReadRun: %v", err)
	}
	if gotRun.SweepName != "remote-sweep" {
		t.Errorf("SweepName = %q", gotRun.SweepName)
	}

	// Back-fill: local file should now exist after the read.
	if _, err := os.Stat(filepath.Join(tmp, "r-remote", "run.yaml")); err != nil {
		t.Errorf("local back-fill missing: %v", err)
	}

	// Cell output read → back-fill the PNG too.
	data, err := comp.ReadCellOutput("r-remote", "cid")
	if err != nil {
		t.Fatalf("composite ReadCellOutput: %v", err)
	}
	if string(data) != "remote-bytes" {
		t.Errorf("bytes mismatch: %q", data)
	}
	if _, err := os.Stat(filepath.Join(tmp, "r-remote", "cells", "cid", "output.png")); err != nil {
		t.Errorf("local PNG back-fill missing: %v", err)
	}
}

func TestCompositeStoreS3URIForCellOutput(t *testing.T) {
	tmp := t.TempDir()
	fake := newFakeS3()
	local := run.NewLocalStore(tmp)
	s3store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")
	comp := run.NewCompositeStore(local, s3store, nil)

	if uri := comp.S3URIForCellOutput("r1", "cid"); uri != "s3://bkt/runs/r1/cells/cid/output.png" {
		t.Errorf("uri = %q", uri)
	}
}

// objectKeys returns a sorted list of object paths in the fake S3.
// Useful for error messages; keeps assertions readable.
func objectKeys(f *fakeS3) []string {
	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		keys = append(keys, k)
	}
	return keys
}
