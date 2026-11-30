// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"os"
	"testing"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

func sample() *store.MemSet {
	set := &entry.EvalSet{
		ID:        "test-set-001",
		Version:   1,
		CreatedAt: time.Date(2026, 1, 14, 22, 0, 0, 0, time.UTC),
		CreatedBy: "test",
		Source:    entry.SetSource{Kind: "file"},
	}
	entries := []entry.Entry{{
		ID:     "entry-1",
		Prompt: "a teapot on a wooden table",
		Native: &entry.Native{
			Workflow: "text-to-image",
			Inputs:   map[string]map[string]any{"6": {"text": "a teapot on a wooden table"}},
		},
		ReferenceOutputs: []entry.OutputArtifact{{Index: 0, Filename: "out.png", SHA256: "deadbeef", SizeBytes: 4}},
		InputImages:      []entry.InputImage{{Filename: "sketch.JPG", ContentType: "image/jpeg"}},
	}}
	return store.NewMemSet(set, entries,
		map[string][]byte{store.BlobKey("entry-1", 0): []byte("ref")},
		map[string][]byte{store.BlobKey("entry-1", 0): []byte("input")})
}

func TestLocalSetStoreRoundTrip(t *testing.T) {
	s := store.NewLocalSetStore(t.TempDir())
	mem := sample()
	if err := mem.Write(s); err != nil {
		t.Fatalf("WriteSet: %v", err)
	}
	if !s.HasSet("test-set-001") {
		t.Fatal("HasSet = false after write")
	}

	set, err := s.ReadSet("test-set-001")
	if err != nil {
		t.Fatalf("ReadSet: %v", err)
	}
	if set.Stats.EntryCount != 1 || set.Stats.ByWorkflow["text-to-image"] != 1 {
		t.Errorf("stats = %+v", set.Stats)
	}

	e, err := s.ReadEntry("test-set-001", "entry-1")
	if err != nil {
		t.Fatalf("ReadEntry: %v", err)
	}
	if e.Prompt != "a teapot on a wooden table" || e.WorkflowName() != "text-to-image" {
		t.Errorf("entry = %+v", e)
	}
	if e.InputImages[0].LocalPath != "entries/entry-1/input/0.jpg" {
		t.Errorf("input local path = %q", e.InputImages[0].LocalPath)
	}

	ref, err := s.ReadReference("test-set-001", "entry-1", 0)
	if err != nil || string(ref) != "ref" {
		t.Errorf("ReadReference = %q, %v", ref, err)
	}
	in, err := s.ReadInputImage("test-set-001", "entry-1", 0)
	if err != nil || string(in) != "input" {
		t.Errorf("ReadInputImage = %q, %v", in, err)
	}
	if _, err := s.ReadInputImage("test-set-001", "entry-1", 3); !os.IsNotExist(err) && err == nil {
		t.Errorf("missing input should error, got %v", err)
	}

	ids, err := s.ListSets()
	if err != nil || len(ids) != 1 || ids[0] != "test-set-001" {
		t.Errorf("ListSets = %v, %v", ids, err)
	}
}

func TestMemSetReader(t *testing.T) {
	mem := sample()
	if _, err := mem.ReadSet("other"); err == nil {
		t.Error("ReadSet with a wrong ID should fail")
	}
	e, err := mem.ReadEntry("test-set-001", "entry-1")
	if err != nil || e.ID != "entry-1" {
		t.Fatalf("ReadEntry = %+v, %v", e, err)
	}
	if _, err := mem.ReadReference("test-set-001", "entry-1", 1); err == nil {
		t.Error("missing reference should error")
	}
	if b, err := mem.ReadInputImage("test-set-001", "entry-1", 0); err != nil || string(b) != "input" {
		t.Errorf("ReadInputImage = %q, %v", b, err)
	}
}
