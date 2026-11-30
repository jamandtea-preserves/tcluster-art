// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/run"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/sweep"
)

func ptr[T any](v T) *T { return &v }

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const twoProviderSweep = `
schema_version: 1
name: runner-test
eval_set: {source: file, path: unused.yaml}
providers:
  - id: workflow-a
    type: comfyui-jobs
    fake: true
    params:
      workflow: text-to-image
      inputs:
        "6": {text: "{{prompt}}"}
        "5": {width: "{{width}}", height: "{{height}}"}
        "3": {seed: "{{seed}}"}
  - id: hosted
    type: openai-images
    label: Hosted
    fake: true
    params: {model: image-model}
`

func parseSweep(t *testing.T, y string) *sweep.Config {
	t.Helper()
	cfg, err := sweep.Parse([]byte(y))
	if err != nil {
		t.Fatalf("sweep.Parse: %v", err)
	}
	return cfg
}

func build(t *testing.T, cfg *sweep.Config) []run.ResolvedProvider {
	t.Helper()
	providers, err := (&run.ProviderFactory{}).Build(cfg.Providers)
	if err != nil {
		t.Fatalf("factory.Build: %v", err)
	}
	return providers
}

func fileSet(prompts ...string) *store.MemSet {
	entries := make([]entry.Entry, len(prompts))
	for i, p := range prompts {
		entries[i] = entry.Entry{ID: "e" + string(rune('1'+i)), Prompt: p, Width: 64, Height: 64, Seed: ptr(int64(i + 1))}
	}
	return store.NewMemSet(&entry.EvalSet{ID: "mem-set", Version: 1, Source: entry.SetSource{Kind: "file"}}, entries, nil, nil)
}

func newRunner(cfg *sweep.Config, set store.SetReader, setID string, rs run.Store, providers []run.ResolvedProvider, noCache bool) *run.Runner {
	return run.NewRunner(cfg, setID, set, rs, providers, run.Options{Concurrency: 2, Logger: quietLogger(), NoCache: noCache})
}

func TestRunnerEndToEndAndLocalCache(t *testing.T) {
	cfg := parseSweep(t, twoProviderSweep)
	providers := build(t, cfg)
	set := fileSet("a red bicycle leaning on a brick wall", "a bowl of lemons on a blue tablecloth")
	rs := run.NewLocalStore(t.TempDir())

	first, err := newRunner(cfg, set, "mem-set", rs, providers, false).Run(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if first.Stats.Cells != 4 || first.Stats.Completed != 4 {
		t.Fatalf("first run stats = %+v, want 4 completed", first.Stats)
	}
	cells, _ := rs.ListCells("run-1")
	for _, c := range cells {
		b, err := rs.ReadCellOutput("run-1", c.ID)
		if err != nil {
			t.Fatalf("cell %s output: %v", c.ID[:8], err)
		}
		if _, _, format, ok := imgutil.Info(b); !ok || format != "png" {
			t.Errorf("cell %s output is not a PNG", c.ID[:8])
		}
		if c.ProviderType == "" || c.EntryDigest == "" {
			t.Errorf("cell %s missing provider type or entry digest", c.ID[:8])
		}
	}

	// Same sweep again: every cell is served from the local cache, with
	// identical cell IDs.
	second, err := newRunner(cfg, set, "mem-set", rs, providers, false).Run(context.Background(), "run-2")
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if second.Stats.Cached != 4 {
		t.Errorf("second run stats = %+v, want 4 cached", second.Stats)
	}
	secondCells, _ := rs.ListCells("run-2")
	if !sameIDs(cells, secondCells) {
		t.Error("cell IDs must be deterministic across runs")
	}

	// --no-cache regenerates.
	third, err := newRunner(cfg, set, "mem-set", rs, providers, true).Run(context.Background(), "run-3")
	if err != nil {
		t.Fatalf("third Run: %v", err)
	}
	if third.Stats.Completed != 4 || third.Stats.Cached != 0 {
		t.Errorf("no-cache run stats = %+v", third.Stats)
	}
}

func TestEditedEntryInvalidatesOnlyItsCells(t *testing.T) {
	cfg := parseSweep(t, twoProviderSweep)
	providers := build(t, cfg)
	rs := run.NewLocalStore(t.TempDir())

	set := fileSet("a teapot", "a lighthouse")
	if _, err := newRunner(cfg, set, "mem-set", rs, providers, false).Run(context.Background(), "run-1"); err != nil {
		t.Fatal(err)
	}
	edited := fileSet("a teapot", "a lighthouse at night")
	got, err := newRunner(cfg, edited, "mem-set", rs, providers, false).Run(context.Background(), "run-2")
	if err != nil {
		t.Fatal(err)
	}
	if got.Stats.Cached != 2 || got.Stats.Completed != 2 {
		t.Errorf("stats = %+v, want 2 cached (unchanged entry) and 2 completed (edited entry)", got.Stats)
	}
}

func TestRunnerSkipsAndFakeHash(t *testing.T) {
	// comfyui-jobs without an inputs template replays native blocks;
	// prompt-only entries are skipped, not failed.
	cfg := parseSweep(t, `
schema_version: 1
name: skips
eval_set: {source: file, path: unused.yaml}
providers:
  - {id: replay, type: comfyui-jobs, fake: true}
`)
	rs := run.NewLocalStore(t.TempDir())
	got, err := newRunner(cfg, fileSet("a teapot"), "mem-set", rs, build(t, cfg), false).Run(context.Background(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Stats.Skipped != 1 || got.Stats.Failed != 0 {
		t.Errorf("stats = %+v, want 1 skipped", got.Stats)
	}
	cells, _ := rs.ListCells("run-1")
	if len(cells) != 1 || !strings.Contains(cells[0].SkipReason, "native") {
		t.Errorf("skip reason = %+v", cells)
	}

	// A fake block never shares a hash (and so cell IDs) with a live one.
	live, _ := run.HashProviderBlock("comfyui-jobs", false, comfyui.Params{})
	fake, _ := run.HashProviderBlock("comfyui-jobs", true, comfyui.Params{})
	if live == fake {
		t.Error("fake and live provider blocks must hash differently")
	}
}

func TestStoredSetNativeReplayAndReport(t *testing.T) {
	sets := store.NewLocalSetStore(filepath.Join("..", "..", "testdata", "eval-sets"))
	cfg := parseSweep(t, `
schema_version: 1
name: replay
eval_set: {source: dispatcher-events, id: sample-harvest}
providers:
  - {id: replay, type: comfyui-jobs, label: Replay}
seeds: [1, 2]
`)
	fakeDispatcher := comfyui.NewFakeDispatcher()
	providers, err := (&run.ProviderFactory{Dispatcher: fakeDispatcher}).Build(cfg.Providers)
	if err != nil {
		t.Fatal(err)
	}
	rs := run.NewLocalStore(t.TempDir())
	got, err := run.NewRunner(cfg, "sample-harvest", sets, rs, providers, run.Options{Logger: quietLogger()}).Run(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got.Stats.Cells != 6 || got.Stats.Completed != 6 {
		t.Fatalf("stats = %+v, want 6 completed (3 entries x 2 seeds)", got.Stats)
	}

	// The edit entry's {"$file": ...} reference uploads its input image,
	// and the sweep seed overrides the native seed.
	var sawFile, sawSeed2 bool
	for _, req := range fakeDispatcher.Submitted {
		if len(req.Files) == 1 && req.Files[0].Filename == "cabin-sketch.png" {
			sawFile = true
		}
		if req.Inputs["3"]["seed"] == int64(2) {
			sawSeed2 = true
		}
	}
	if !sawFile || !sawSeed2 {
		t.Errorf("file upload=%v seed override=%v", sawFile, sawSeed2)
	}

	if err := run.GenerateReport(rs, sets, "run-1", ""); err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	html, err := os.ReadFile(filepath.Join(rs.RunDir("run-1"), "report", "report.html"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Reference", "Input", "Replay", "a lighthouse on a rocky point at dusk", "data:image/png;base64,"} {
		if !strings.Contains(string(html), want) {
			t.Errorf("report.html missing %q", want)
		}
	}
	if _, err := os.Stat(filepath.Join(rs.RunDir("run-1"), "report", "report_thin.html")); err == nil {
		t.Error("thin report should only be written when MLflow is active")
	}
	for _, f := range []string{"report.txt", "cells_summary.json"} {
		if _, err := os.Stat(filepath.Join(rs.RunDir("run-1"), "report", f)); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
}

func TestFactoryErrors(t *testing.T) {
	cases := map[string]string{
		"unknown type":       `[{id: a, type: some-vendor}]`,
		"unknown param":      `[{id: a, type: openai-images, params: {model: m, colour: red}}]`,
		"missing model":      `[{id: a, type: openai-images}]`,
		"no dispatcher url":  `[{id: a, type: comfyui-jobs}]`,
		"bad template":       `[{id: a, type: comfyui-jobs, fake: true, params: {workflow: w, inputs: {"6": {text: "{{promt}}"}}}}]`,
		"template no workfl": `[{id: a, type: comfyui-jobs, fake: true, params: {inputs: {"6": {text: "{{prompt}}"}}}}]`,
	}
	for name, providers := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := parseSweep(t, "schema_version: 1\nname: f\neval_set: {source: file, path: x.yaml}\nproviders: "+providers+"\n")
			f := &run.ProviderFactory{Getenv: func(string) string { return "" }}
			if _, err := f.Build(cfg.Providers); err == nil {
				t.Error("expected an error")
			}
		})
	}

	// DISPATCHER_URL set: a live comfyui-jobs provider builds (no
	// network until a cell runs).
	cfg := parseSweep(t, "schema_version: 1\nname: f\neval_set: {source: file, path: x.yaml}\nproviders: [{id: a, type: comfyui-jobs}]\n")
	f := &run.ProviderFactory{Getenv: func(k string) string {
		if k == run.EnvDispatcherURL {
			return "http://localhost:1"
		}
		return ""
	}}
	if _, err := f.Build(cfg.Providers); err != nil {
		t.Errorf("Build with DISPATCHER_URL: %v", err)
	}

	// ForceFake overrides missing configuration.
	if _, err := (&run.ProviderFactory{ForceFake: true, Getenv: func(string) string { return "" }}).Build(cfg.Providers); err != nil {
		t.Errorf("Build with ForceFake: %v", err)
	}
}

func sameIDs(a, b []*run.Cell) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]bool{}
	for _, c := range a {
		seen[c.ID] = true
	}
	for _, c := range b {
		if !seen[c.ID] {
			return false
		}
	}
	return true
}
