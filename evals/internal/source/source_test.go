// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package source_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/source"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

func TestFileSourceExampleSet(t *testing.T) {
	src := &source.FileSource{Path: filepath.Join("..", "..", "examples", "eval-set.yaml")}
	mem, err := src.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if mem.Set.ID != "example-prompts" || mem.Set.Version != 1 {
		t.Errorf("set = %s v%d", mem.Set.ID, mem.Set.Version)
	}
	if n := len(mem.Entries); n < 8 || n > 12 {
		t.Errorf("example set has %d entries, want 8-12", n)
	}
	sketches := 0
	for _, e := range mem.Entries {
		if e.Prompt == "" || e.Width == 0 || e.Seed == nil {
			t.Errorf("entry %s is missing prompt, size or seed", e.ID)
		}
		for i := range e.InputImages {
			sketches++
			b, err := mem.ReadInputImage(mem.Set.ID, e.ID, i)
			if err != nil {
				t.Fatalf("input image: %v", err)
			}
			if _, _, format, ok := imgutil.Info(b); !ok || format != "png" {
				t.Errorf("entry %s input %d is not a PNG", e.ID, i)
			}
			if e.InputImages[i].SHA256 == "" || e.InputImages[i].ContentType != "image/png" {
				t.Errorf("input image metadata = %+v", e.InputImages[i])
			}
		}
	}
	if sketches == 0 {
		t.Error("example set should include at least one sketch input")
	}
}

func TestFileSourceValidation(t *testing.T) {
	cases := map[string]string{
		"no id":         "entries: [{id: a, prompt: p}]",
		"no entries":    "id: s\nentries: []",
		"dup entry":     "id: s\nentries: [{id: a, prompt: p}, {id: a, prompt: q}]",
		"no prompt":     "id: s\nentries: [{id: a}]",
		"half size":     "id: s\nentries: [{id: a, prompt: p, width: 10}]",
		"unsafe id":     "id: s\nentries: [{id: ../a, prompt: p}]",
		"unknown key":   "id: s\nentries: [{id: a, prompt: p, promt: q}]",
		"missing image": "id: s\nentries: [{id: a, prompt: p, input_images: [nope.png]}]",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "set.yaml")
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := (&source.FileSource{Path: p}).Load(context.Background()); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestFileSourceNativeAndReference(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ref.png"), imgutil.Placeholder("ref", 8, 8), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `
id: native-set
entries:
  - id: exact
    native:
      workflow: text-to-image
      inputs: {"6": {text: "a teapot"}}
    reference_image: ref.png
`
	p := filepath.Join(dir, "set.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	mem, err := (&source.FileSource{Path: p}).Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	e := mem.Entries[0]
	if e.WorkflowName() != "text-to-image" || e.Native.Inputs["6"]["text"] != "a teapot" {
		t.Errorf("native = %+v", e.Native)
	}
	if mem.Set.Version != 1 {
		t.Errorf("version should default to 1, got %d", mem.Set.Version)
	}
	if _, err := mem.ReadReference("native-set", "exact", 0); err != nil {
		t.Errorf("reference: %v", err)
	}
}

func TestDispatcherEventsLocal(t *testing.T) {
	testdata := filepath.Join("..", "..", "testdata")
	src := source.NewDispatcherEvents(source.EventsConfig{
		Location: filepath.Join(testdata, "events"),
		BlobsDir: filepath.Join(testdata, "blobs"),
		From:     time.Date(2026, 1, 14, 0, 0, 0, 0, time.UTC),
		To:       time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		SetID:    "harvest-test",
		Fields: map[string]source.FieldMap{
			"text-to-image": {Prompt: "6.text", Width: "5.width", Height: "5.height", Seed: "3.seed"},
			"*":             {Prompt: "6.text"},
		},
	}, nil, nil)

	mem, err := src.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// job-a and job-c completed; job-b failed; job-x is another
	// source; job-late is outside the window.
	if len(mem.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(mem.Entries))
	}
	a, c := mem.Entries[0], mem.Entries[1]
	if a.ID != "job-a" || c.ID != "job-c" {
		t.Fatalf("entry order = %s, %s", a.ID, c.ID)
	}

	if a.Prompt != "a red bicycle leaning on a brick wall" || a.Width != 1024 || a.Height != 768 {
		t.Errorf("job-a normalized = %q %dx%d", a.Prompt, a.Width, a.Height)
	}
	if a.Seed == nil || *a.Seed != 7 {
		t.Errorf("job-a seed = %v", a.Seed)
	}
	if a.WorkflowName() != "text-to-image" || a.Native.WorkflowSHA256 != "aaa" {
		t.Errorf("job-a native = %+v", a.Native)
	}
	if a.OriginalDurationMS != 21000 {
		t.Errorf("job-a duration = %d", a.OriginalDurationMS)
	}
	if a.Labels["client"] != "example" {
		t.Errorf("job-a labels = %v", a.Labels)
	}
	ref, err := mem.ReadReference("harvest-test", "job-a", 0)
	if err != nil || a.ReferenceOutputs[0].SHA256 == "" {
		t.Fatalf("job-a reference: %v", err)
	}
	if _, _, format, ok := imgutil.Info(ref); !ok || format != "png" {
		t.Error("job-a reference is not a PNG")
	}

	// job-c falls back to the "*" field map and keeps its effective seed.
	if c.Prompt != "a small wooden cabin, watercolor" || c.Width != 0 {
		t.Errorf("job-c normalized = %q %dx%d", c.Prompt, c.Width, c.Height)
	}
	if c.Seed == nil || *c.Seed != 99 {
		t.Errorf("job-c seed = %v", c.Seed)
	}
	if len(c.InputImages) != 1 || c.InputImages[0].Filename != "cabin-sketch.png" {
		t.Fatalf("job-c inputs = %+v", c.InputImages)
	}
	if _, err := mem.ReadInputImage("harvest-test", "job-c", 0); err != nil {
		t.Errorf("job-c input: %v", err)
	}

	// Round-trip through the local set store.
	ls := store.NewLocalSetStore(t.TempDir())
	if err := mem.Write(ls); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if e, err := ls.ReadEntry("harvest-test", "job-c"); err != nil || e.Native.Inputs["10"] == nil {
		t.Errorf("stored job-c = %+v, %v", e, err)
	}
}

func TestDispatcherEventsErrors(t *testing.T) {
	testdata := filepath.Join("..", "..", "testdata")
	base := source.EventsConfig{
		Location: filepath.Join(testdata, "events"),
		From:     time.Date(2026, 1, 14, 0, 0, 0, 0, time.UTC),
		To:       time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		SetID:    "x",
	}

	// No blobs dir and no S3 client: every image fetch fails.
	_, err := source.NewDispatcherEvents(base, nil, nil).Load(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no entries") {
		t.Errorf("want no-entries error, got %v", err)
	}

	empty := base
	empty.From = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	empty.To = time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	if _, err := source.NewDispatcherEvents(empty, nil, nil).Load(context.Background()); err == nil {
		t.Error("empty window should error")
	}

	s3loc := base
	s3loc.Location = "s3://example-events/comfyui-dispatcher"
	if _, err := source.NewDispatcherEvents(s3loc, nil, nil).Load(context.Background()); err == nil {
		t.Error("s3 location without a client should error")
	}
}

func TestFieldMapValidate(t *testing.T) {
	if err := (source.FieldMap{Prompt: "6.text"}).Validate(); err != nil {
		t.Error(err)
	}
	if err := (source.FieldMap{Prompt: "6"}).Validate(); err == nil {
		t.Error("expected error for a reference without a field")
	}
}
