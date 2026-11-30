// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureStdout runs fn with the package's stdout redirected.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	prev := stdout
	stdout = &buf
	defer func() { stdout = prev }()
	err := fn()
	return buf.String(), err
}

func TestDryRunExample(t *testing.T) {
	t.Setenv(EnvMLflowTrackingURI, "")
	t.Setenv("DISPATCHER_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	work := t.TempDir()
	sweepPath := filepath.Join("..", "..", "examples", "dry-run.yaml")

	out, err := captureStdout(t, func() error {
		return Run([]string{"run", sweepPath, "--work-dir", work, "--run-id", "dry-1"})
	})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	// 10 entries x 3 providers.
	if !strings.Contains(out, "cells=30 completed=30 cached=0 failed=0 skipped=0") {
		t.Errorf("unexpected summary:\n%s", out)
	}
	report := filepath.Join(work, "runs", "dry-1", "report", "report.html")
	html, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	for _, want := range []string{"Workflow: 30 steps (fake)", "Hosted model (fake)", "a red bicycle leaning on a brick wall", "Input"} {
		if !strings.Contains(string(html), want) {
			t.Errorf("report missing %q", want)
		}
	}

	// Second run: everything comes from the local cache.
	out, err = captureStdout(t, func() error {
		return Run([]string{"run", "--work-dir", work, "--run-id", "dry-2", sweepPath})
	})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if !strings.Contains(out, "cached=30") {
		t.Errorf("second run should be fully cached:\n%s", out)
	}
}

func TestRunForceFakeAndErrors(t *testing.T) {
	t.Setenv(EnvMLflowTrackingURI, "")
	t.Setenv("DISPATCHER_URL", "")
	work := t.TempDir()
	compare := filepath.Join("..", "..", "examples", "compare.yaml")

	// The live compare sweep needs DISPATCHER_URL...
	if _, err := captureStdout(t, func() error {
		return Run([]string{"run", compare, "--work-dir", work})
	}); err == nil || !strings.Contains(err.Error(), "DISPATCHER_URL") {
		t.Errorf("want DISPATCHER_URL error, got %v", err)
	}
	// ...and runs offline with --fake.
	out, err := captureStdout(t, func() error {
		return Run([]string{"run", compare, "--work-dir", work, "--fake", "--run-id", "fake-1"})
	})
	if err != nil || !strings.Contains(out, "completed=30") {
		t.Errorf("--fake run: %v\n%s", err, out)
	}

	if _, err := captureStdout(t, func() error {
		return Run([]string{"run", compare, "--store", "/tmp/not-s3", "--fake", "--work-dir", work})
	}); err == nil || !strings.Contains(err.Error(), "s3://") {
		t.Errorf("want --store error, got %v", err)
	}
	if err := Run([]string{"nope"}); err == nil {
		t.Error("unknown command should error")
	}
	if _, err := captureStdout(t, func() error { return Run([]string{"run"}) }); err == nil {
		t.Error("run without a sweep should error")
	}
}

func TestHarvestThenReplay(t *testing.T) {
	t.Setenv(EnvMLflowTrackingURI, "")
	work := t.TempDir()
	testdata := filepath.Join("..", "..", "testdata")

	fields := filepath.Join(work, "fields.yaml")
	if err := os.WriteFile(fields, []byte(`"*": {prompt: "6.text", width: "5.width", height: "5.height"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error {
		return Run([]string{"harvest",
			"--events", filepath.Join(testdata, "events"),
			"--blobs-dir", filepath.Join(testdata, "blobs"),
			"--from", "2026-01-14", "--to", "2026-01-15",
			"--fields", fields,
			"--set-id", "harvest-test",
			"--work-dir", work,
		})
	})
	if err != nil {
		t.Fatalf("harvest: %v\n%s", err, out)
	}
	if !strings.Contains(out, "entries: 2") {
		t.Errorf("harvest output:\n%s", out)
	}

	sweepPath := filepath.Join(work, "replay.yaml")
	sweepYAML := `
schema_version: 1
name: replay
eval_set: {source: dispatcher-events, id: harvest-test}
providers:
  - {id: replay, type: comfyui-jobs, fake: true}
  - {id: hosted, type: openai-images, fake: true, params: {model: m}}
`
	if err := os.WriteFile(sweepPath, []byte(sweepYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = captureStdout(t, func() error {
		return Run([]string{"run", sweepPath, "--work-dir", work, "--run-id", "replay-1"})
	})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "cells=4 completed=4") {
		t.Errorf("replay summary:\n%s", out)
	}

	// A set that was never harvested, with no events to harvest from.
	missing := strings.Replace(sweepYAML, "harvest-test", "never-harvested", 1)
	if err := os.WriteFile(sweepPath, []byte(missing), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdout(t, func() error {
		return Run([]string{"run", sweepPath, "--work-dir", work})
	}); err == nil || !strings.Contains(err.Error(), "imgevals harvest") {
		t.Errorf("want a harvest hint, got %v", err)
	}
}

func TestHarvestOnFirstUse(t *testing.T) {
	t.Setenv(EnvMLflowTrackingURI, "")
	work := t.TempDir()
	testdata, err := filepath.Abs(filepath.Join("..", "..", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	sweepPath := filepath.Join(work, "replay.yaml")
	y := `
schema_version: 1
name: replay
eval_set:
  source: dispatcher-events
  id: auto-harvest
  events: ` + filepath.Join(testdata, "events") + `
  blobs_dir: ` + filepath.Join(testdata, "blobs") + `
  from: 2026-01-14T00:00:00Z
  to: 2026-01-15T00:00:00Z
  fields:
    "*": {prompt: "6.text"}
providers:
  - {id: replay, type: comfyui-jobs, fake: true}
`
	if err := os.WriteFile(sweepPath, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error {
		return Run([]string{"run", sweepPath, "--work-dir", work})
	})
	if err != nil || !strings.Contains(out, "completed=2") {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(work, "eval-sets", "auto-harvest", "manifest.yaml")); err != nil {
		t.Errorf("harvested set not saved: %v", err)
	}
}

func TestGeneratedRunIDsDoNotCollide(t *testing.T) {
	t.Setenv(EnvMLflowTrackingURI, "")
	work := t.TempDir()
	sweepPath := filepath.Join("..", "..", "examples", "dry-run.yaml")
	for i := 0; i < 2; i++ {
		if _, err := captureStdout(t, func() error {
			return Run([]string{"run", sweepPath, "--work-dir", work})
		}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := os.ReadDir(filepath.Join(work, "runs"))
	if err != nil || len(runs) != 2 {
		t.Errorf("want 2 run directories, got %d (%v)", len(runs), err)
	}
}

func TestVersion(t *testing.T) {
	out, err := captureStdout(t, func() error { return Run([]string{"version"}) })
	if err != nil || !strings.HasPrefix(out, "imgevals ") {
		t.Errorf("version = %q, %v", out, err)
	}
}
