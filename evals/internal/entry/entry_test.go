// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package entry_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"gopkg.in/yaml.v3"
)

func ptr[T any](v T) *T { return &v }

func sampleEntry() entry.Entry {
	return entry.Entry{
		ID:             "f47ac10b-58cc-4372-a567-0e02b2c3d479",
		Prompt:         "a lighthouse on a rocky point at dusk",
		NegativePrompt: "blurry",
		Width:          1024,
		Height:         768,
		Seed:           ptr(int64(1234567890)),
		Labels:         map[string]string{"category": "landscape"},
		Native: &entry.Native{
			Workflow:       "text-to-image",
			WorkflowSHA256: "7e4a9f00",
			Inputs: map[string]map[string]any{
				"6": {"text": "a lighthouse on a rocky point at dusk"},
				"3": {"seed": float64(1234567890)},
			},
		},
		CapturedAt: time.Date(2026, 1, 14, 21, 33, 54, 0, time.UTC),
		Source: entry.EntrySource{
			Kind:          "dispatcher-event",
			EventType:     "job_completed",
			OriginalJobID: "00000000-0000-4000-8000-000000000001",
		},
		ReferenceOutputs: []entry.OutputArtifact{{
			Index:     0,
			Filename:  "text-to-image_00008_.png",
			SHA256:    "f1e2d3c4",
			SizeBytes: 3805712,
			LocalPath: "entries/f47ac10b/reference/0.png",
		}},
	}
}

func sampleSet() entry.EvalSet {
	return entry.EvalSet{
		ID:        "example-2026-01-14",
		Version:   1,
		CreatedAt: time.Date(2026, 1, 14, 22, 0, 0, 0, time.UTC),
		CreatedBy: "imgevals",
		Source:    entry.SetSource{Kind: "file"},
		Entries:   []entry.SetEntry{{ID: "f47ac10b-58cc-4372-a567-0e02b2c3d479", Path: "entries/f47ac10b"}},
		Stats:     entry.SetStats{EntryCount: 1, ByWorkflow: map[string]int{"text-to-image": 1}},
	}
}

func TestEntryYAMLRoundTrip(t *testing.T)   { roundTripYAML(t, sampleEntry()) }
func TestEntryJSONRoundTrip(t *testing.T)   { roundTripJSON(t, sampleEntry()) }
func TestEvalSetYAMLRoundTrip(t *testing.T) { roundTripYAML(t, sampleSet()) }

func TestDigestStableAndSensitive(t *testing.T) {
	a := sampleEntry()
	b := sampleEntry()
	if a.Digest() != b.Digest() {
		t.Fatal("digest must be deterministic for equal entries")
	}

	// Labels and provenance do not change what gets generated.
	b.Labels = map[string]string{"category": "other"}
	b.Source.OriginalJobID = "different"
	b.ReferenceOutputs = nil
	if a.Digest() != b.Digest() {
		t.Error("digest must ignore labels, source and reference outputs")
	}

	// Anything that changes generation changes the digest.
	mutations := map[string]func(e *entry.Entry){
		"prompt":   func(e *entry.Entry) { e.Prompt += "!" },
		"negative": func(e *entry.Entry) { e.NegativePrompt = "" },
		"width":    func(e *entry.Entry) { e.Width = 512 },
		"seed":     func(e *entry.Entry) { e.Seed = ptr(int64(1)) },
		"native":   func(e *entry.Entry) { e.Native.Inputs["3"]["seed"] = float64(2) },
		"input": func(e *entry.Entry) {
			e.InputImages = []entry.InputImage{{Filename: "in.png", SHA256: "abc"}}
		},
	}
	for name, mutate := range mutations {
		c := sampleEntry()
		mutate(&c)
		if c.Digest() == a.Digest() {
			t.Errorf("mutating %s should change the digest", name)
		}
	}
}

func roundTripYAML[T any](t *testing.T, original T) {
	t.Helper()
	data, err := yaml.Marshal(original)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	var decoded T
	if err := yaml.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	data2, err := yaml.Marshal(decoded)
	if err != nil {
		t.Fatalf("yaml.Marshal (re-encode): %v", err)
	}
	if string(data) != string(data2) {
		t.Errorf("YAML round-trip mismatch:\n--- original ---\n%s\n--- decoded ---\n%s", data, data2)
	}
}

func roundTripJSON[T any](t *testing.T, original T) {
	t.Helper()
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded T
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	data2, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("json.Marshal (re-encode): %v", err)
	}
	if string(data) != string(data2) {
		t.Errorf("JSON round-trip mismatch:\n--- original ---\n%s\n--- decoded ---\n%s", data, data2)
	}
}
