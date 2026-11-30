// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package sweep_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/sweep"
)

const validYAML = `
schema_version: 1
name: compare-two
description: |
  Two providers against the example set.
eval_set:
  source: file
  path: eval-set.yaml
  limit: 5
providers:
  - id: workflow-a
    type: comfyui-jobs
    params:
      workflow: text-to-image
      inputs:
        "6": {text: "{{prompt}}"}
  - id: hosted
    type: openai-images
    label: Hosted reference
    params:
      model: image-model
      size: auto
seeds: [1, 2]
mlflow:
  experiment: evals/compare
output:
  dir: work/runs
`

func TestParseValid(t *testing.T) {
	cfg, err := sweep.Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Name != "compare-two" || cfg.EvalSet.Source != "file" || cfg.EvalSet.Limit != 5 {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.EvalSet.File == nil || cfg.EvalSet.File.Path != "eval-set.yaml" {
		t.Errorf("file eval set = %+v", cfg.EvalSet.File)
	}
	if len(cfg.Providers) != 2 {
		t.Fatalf("providers = %d", len(cfg.Providers))
	}
	if cfg.Providers[0].Label != "workflow-a" {
		t.Errorf("label should default to id, got %q", cfg.Providers[0].Label)
	}
	if cfg.Providers[1].Label != "Hosted reference" {
		t.Errorf("explicit label lost: %q", cfg.Providers[1].Label)
	}
	if len(cfg.Seeds) != 2 {
		t.Errorf("seeds = %v", cfg.Seeds)
	}

	var params struct {
		Model string `yaml:"model"`
		Size  string `yaml:"size"`
	}
	if err := cfg.Providers[1].DecodeParams(&params); err != nil {
		t.Fatalf("DecodeParams: %v", err)
	}
	if params.Model != "image-model" || params.Size != "auto" {
		t.Errorf("params = %+v", params)
	}
}

func TestDecodeParamsStrict(t *testing.T) {
	cfg, err := sweep.Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	var onlyModel struct {
		Model string `yaml:"model"`
	}
	err = cfg.Providers[1].DecodeParams(&onlyModel)
	if err == nil || !strings.Contains(err.Error(), "size") {
		t.Errorf("unknown param key should be rejected, got %v", err)
	}
}

func TestDefaultExperiment(t *testing.T) {
	y := strings.Replace(validYAML, "mlflow:\n  experiment: evals/compare\n", "", 1)
	cfg, err := sweep.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MLflow.Experiment != "imgevals/compare-two" {
		t.Errorf("experiment = %q", cfg.MLflow.Experiment)
	}
}

func TestDispatcherEventsEvalSet(t *testing.T) {
	y := `
schema_version: 1
name: replay
eval_set:
  source: dispatcher-events
  id: harvest-2026-01-14
  events: s3://example-events/comfyui-dispatcher
  from: 2026-01-14T00:00:00Z
  workflows: [text-to-image]
  fields:
    text-to-image: {prompt: "6.text", seed: "3.seed"}
providers:
  - {id: replay, type: comfyui-jobs}
`
	cfg, err := sweep.Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ev := cfg.EvalSet.Events
	if ev == nil || ev.ID != "harvest-2026-01-14" || ev.Fields["text-to-image"].Prompt != "6.text" {
		t.Errorf("events = %+v", ev)
	}
	if cfg.EvalSet.SetID() != "harvest-2026-01-14" {
		t.Errorf("SetID = %q", cfg.EvalSet.SetID())
	}
}

func TestRejects(t *testing.T) {
	cases := []struct {
		name, from, to, want string
	}{
		{"schema version", "schema_version: 1", "schema_version: 99", "schema_version"},
		{"unknown source", "source: file", "source: synthetic", "synthetic"},
		{"file key on events", "source: file", "source: dispatcher-events", "path"},
		{"missing name", "name: compare-two", "", "name"},
		{"missing type", "    type: openai-images\n", "", "type"},
		{"duplicate id", "id: hosted", "id: workflow-a", "workflow-a"},
		{"duplicate label", "label: Hosted reference", "label: workflow-a", "label"},
		{"unsafe id", "id: hosted", "id: ../hosted", "id"},
		{"s3 output", "dir: work/runs", "dir: s3://bucket/runs", "--store"},
		{"unknown top-level key", "seeds: [1, 2]", "seeds: [1, 2]\nunknown_future_thing: true", "unknown_future_thing"},
		{"unknown eval_set key", "limit: 5", "limit: 5\n  bogus: 1", "bogus"},
		{"negative limit", "limit: 5", "limit: -1", "limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := strings.Replace(validYAML, tc.from, tc.to, 1)
			if y == validYAML {
				t.Fatalf("replacement %q did not apply", tc.from)
			}
			_, err := sweep.Parse([]byte(y))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("expected error containing %q, got: %v", tc.want, err)
			}
		})
	}
}

func TestRejectMissingEvalSet(t *testing.T) {
	y := `
schema_version: 1
name: s
providers: [{id: a, type: comfyui-jobs}]
`
	if _, err := sweep.Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), "eval_set") {
		t.Errorf("got %v", err)
	}
}

func TestLoadResolvesRelativePaths(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sweep.yaml")
	if err := os.WriteFile(p, []byte(validYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := sweep.Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.ResolvePath(cfg.EvalSet.File.Path); got != filepath.Join(dir, "eval-set.yaml") {
		t.Errorf("ResolvePath = %q", got)
	}
	if got := cfg.ResolvePath("s3://b/k"); got != "s3://b/k" {
		t.Errorf("URIs must pass through, got %q", got)
	}
}

func TestSeedsDefaultNil(t *testing.T) {
	y := `
schema_version: 1
name: s
eval_set: {source: file, path: set.yaml}
providers: [{id: a, type: comfyui-jobs}]
`
	cfg, err := sweep.Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Seeds != nil {
		t.Errorf("Seeds = %v, want nil", cfg.Seeds)
	}
}
