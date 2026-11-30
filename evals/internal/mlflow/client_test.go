// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mlflow_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/mlflow"
)

// fakeServer is a minimal mock MLflow tracking server. It implements
// only the endpoints our Client touches, keyed by path.
type fakeServer struct {
	t *testing.T

	experiments    map[string]string // name → experiment_id
	experimentsCnt int

	runs        map[string]map[string]any // run_id → run blob
	runsCnt     int
	lastBatch   map[string]any
	lastUpdates []map[string]any

	searchFilter       string
	searchExperimentID []string
	searchReturnRunID  string
	searchReturnTag    string // value expected
}

func newFakeServer(t *testing.T) *fakeServer {
	return &fakeServer{
		t:           t,
		experiments: make(map[string]string),
		runs:        make(map[string]map[string]any),
	}
}

func (f *fakeServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/2.0/mlflow/experiments/get-by-name", f.handleGetExperimentByName)
	mux.HandleFunc("/api/2.0/mlflow/experiments/search", f.handleSearchExperiments)
	mux.HandleFunc("/api/2.0/mlflow/experiments/create", f.handleCreateExperiment)
	mux.HandleFunc("/api/2.0/mlflow/runs/create", f.handleCreateRun)
	mux.HandleFunc("/api/2.0/mlflow/runs/update", f.handleUpdateRun)
	mux.HandleFunc("/api/2.0/mlflow/runs/log-parameter", f.handleLogParam)
	mux.HandleFunc("/api/2.0/mlflow/runs/log-metric", f.handleLogMetric)
	mux.HandleFunc("/api/2.0/mlflow/runs/set-tag", f.handleSetTag)
	mux.HandleFunc("/api/2.0/mlflow/runs/log-batch", f.handleLogBatch)
	mux.HandleFunc("/api/2.0/mlflow/runs/search", f.handleSearchRuns)
	mux.HandleFunc("/api/2.0/mlflow/runs/get", f.handleGetRun)
	return mux
}

func (f *fakeServer) handleGetExperimentByName(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("experiment_name")
	id, ok := f.experiments[name]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{
		"experiment": map[string]any{
			"experiment_id":     id,
			"name":              name,
			"artifact_location": "s3://fake/",
			"lifecycle_stage":   "active",
		},
	})
}

func (f *fakeServer) handleSearchExperiments(w http.ResponseWriter, r *http.Request) {
	exps := make([]map[string]any, 0, len(f.experiments))
	for _, id := range f.experiments {
		exps = append(exps, map[string]any{"experiment_id": id})
	}
	writeJSON(w, map[string]any{"experiments": exps})
}

func (f *fakeServer) handleCreateExperiment(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.experimentsCnt++
	id := "exp-" + strconv.Itoa(f.experimentsCnt)
	f.experiments[body.Name] = id
	writeJSON(w, map[string]any{"experiment_id": id})
}

func (f *fakeServer) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExperimentID string           `json:"experiment_id"`
		RunName      string           `json:"run_name"`
		StartTime    int64            `json:"start_time"`
		Tags         []map[string]any `json:"tags"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.runsCnt++
	runID := "run-" + strconv.Itoa(f.runsCnt)
	tags := make([]map[string]any, 0)
	for _, t := range body.Tags {
		tags = append(tags, t)
	}
	run := map[string]any{
		"info": map[string]any{
			"run_id":        runID,
			"experiment_id": body.ExperimentID,
			"run_name":      body.RunName,
			"status":        "RUNNING",
			"artifact_uri":  "s3://fake-mlflow-artifacts/" + body.ExperimentID + "/" + runID + "/artifacts",
			"start_time":    body.StartTime,
			"end_time":      int64(0),
		},
		"data": map[string]any{
			"metrics": []any{},
			"params":  []any{},
			"tags":    tags,
		},
	}
	f.runs[runID] = run
	writeJSON(w, map[string]any{"run": run})
}

func (f *fakeServer) handleUpdateRun(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.lastUpdates = append(f.lastUpdates, body)
	runID, _ := body["run_id"].(string)
	if run, ok := f.runs[runID]; ok {
		info := run["info"].(map[string]any)
		info["status"] = body["status"]
		info["end_time"] = body["end_time"]
	}
	writeJSON(w, map[string]any{})
}

func (f *fakeServer) handleLogParam(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RunID string `json:"run_id"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if run, ok := f.runs[body.RunID]; ok {
		data := run["data"].(map[string]any)
		params, _ := data["params"].([]any)
		data["params"] = append(params, map[string]any{"key": body.Key, "value": body.Value})
	}
	writeJSON(w, map[string]any{})
}

func (f *fakeServer) handleLogMetric(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{})
}

func (f *fakeServer) handleSetTag(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RunID string `json:"run_id"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if run, ok := f.runs[body.RunID]; ok {
		data := run["data"].(map[string]any)
		tags, _ := data["tags"].([]any)
		data["tags"] = append(tags, map[string]any{"key": body.Key, "value": body.Value})
	}
	writeJSON(w, map[string]any{})
}

func (f *fakeServer) handleLogBatch(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.lastBatch = body
	writeJSON(w, map[string]any{})
}

func (f *fakeServer) handleSearchRuns(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExperimentIDs []string `json:"experiment_ids"`
		Filter        string   `json:"filter"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.searchFilter = body.Filter
	f.searchExperimentID = body.ExperimentIDs

	runs := []any{}
	if f.searchReturnRunID != "" && strings.Contains(body.Filter, f.searchReturnTag) {
		if run, ok := f.runs[f.searchReturnRunID]; ok {
			runs = append(runs, run)
		}
	}
	writeJSON(w, map[string]any{"runs": runs})
}

func (f *fakeServer) handleGetRun(w http.ResponseWriter, r *http.Request) {
	runID := r.URL.Query().Get("run_id")
	run, ok := f.runs[runID]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"run": run})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// --- tests ---

func TestClientAvailable(t *testing.T) {
	if mlflow.NewClient("").Available() {
		t.Error("empty baseURL should not be Available")
	}
	if !mlflow.NewClient("http://example").Available() {
		t.Error("non-empty baseURL should be Available")
	}
}

func TestClientReturnsErrNoTrackingURIWhenUnconfigured(t *testing.T) {
	ctx := context.Background()
	c := mlflow.NewClient("")
	if _, err := c.GetRun(ctx, "x"); err != mlflow.ErrNoTrackingURI {
		t.Errorf("GetRun: %v, want ErrNoTrackingURI", err)
	}
	if err := c.LogParam(ctx, "r", "k", "v"); err != mlflow.ErrNoTrackingURI {
		t.Errorf("LogParam: %v, want ErrNoTrackingURI", err)
	}
}

func TestGetOrCreateExperiment(t *testing.T) {
	fs := newFakeServer(t)
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	c := mlflow.NewClient(srv.URL)
	ctx := context.Background()

	// First call: experiment does not exist, creates it.
	id1, err := c.GetOrCreateExperiment(ctx, "eval/smoke")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if id1 == "" {
		t.Fatal("empty experiment ID")
	}

	// Second call: existing experiment, returns same ID without
	// creating a duplicate.
	id2, err := c.GetOrCreateExperiment(ctx, "eval/smoke")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if id1 != id2 {
		t.Errorf("second call returned different ID: %q vs %q", id1, id2)
	}
	if fs.experimentsCnt != 1 {
		t.Errorf("experimentsCnt = %d, want 1", fs.experimentsCnt)
	}
}

func TestCreateRunLogBatchUpdateCycle(t *testing.T) {
	fs := newFakeServer(t)
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	c := mlflow.NewClient(srv.URL)
	ctx := context.Background()

	expID, err := c.GetOrCreateExperiment(ctx, "eval/smoke")
	if err != nil {
		t.Fatalf("GetOrCreateExperiment: %v", err)
	}

	run, err := c.CreateRun(ctx, expID, "cell-001", []mlflow.TagEntry{
		{Key: "sweep.id", Value: "sweep-1"},
		{Key: "cell_id", Value: "abc123"},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if run.Status != mlflow.StatusRunning {
		t.Errorf("new run status = %q, want RUNNING", run.Status)
	}

	if err := c.LogBatch(ctx, run.RunID,
		[]mlflow.MetricEntry{{Key: "duration_ms", Value: 1234, Step: 0}},
		[]mlflow.ParamEntry{{Key: "provider", Value: "openai-images"}},
		[]mlflow.TagEntry{{Key: "entry_id", Value: "e1"}},
	); err != nil {
		t.Fatalf("LogBatch: %v", err)
	}
	if fs.lastBatch["run_id"] != run.RunID {
		t.Errorf("lastBatch run_id = %v, want %v", fs.lastBatch["run_id"], run.RunID)
	}

	if err := c.UpdateRun(ctx, run.RunID, mlflow.StatusFinished, 0); err != nil {
		t.Fatalf("UpdateRun: %v", err)
	}
	if len(fs.lastUpdates) != 1 {
		t.Fatalf("expected 1 update, got %d", len(fs.lastUpdates))
	}
	if fs.lastUpdates[0]["status"] != string(mlflow.StatusFinished) {
		t.Errorf("update status = %v, want FINISHED", fs.lastUpdates[0]["status"])
	}
}

func TestSearchRunByTag(t *testing.T) {
	fs := newFakeServer(t)
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	c := mlflow.NewClient(srv.URL)
	ctx := context.Background()

	expID, _ := c.GetOrCreateExperiment(ctx, "eval/smoke")
	run, _ := c.CreateRun(ctx, expID, "cell-1", nil)

	// Absent tag: returns (nil, nil), not an error.
	got, err := c.SearchRunByTag(ctx, "cell_id", "missing")
	if err != nil {
		t.Fatalf("search missing: %v", err)
	}
	if got != nil {
		t.Errorf("search missing returned %v, want nil", got)
	}

	// Configure the fake to return the run when the filter matches.
	fs.searchReturnRunID = run.RunID
	fs.searchReturnTag = "deadbeef"
	got, err = c.SearchRunByTag(ctx, "cell_id", "deadbeef")
	if err != nil {
		t.Fatalf("search present: %v", err)
	}
	if got == nil || got.RunID != run.RunID {
		t.Errorf("search present returned %v, want run %q", got, run.RunID)
	}
	if !strings.Contains(fs.searchFilter, "cell_id") || !strings.Contains(fs.searchFilter, "deadbeef") {
		t.Errorf("filter malformed: %q", fs.searchFilter)
	}
}

func TestLogBatchEmptyIsNoop(t *testing.T) {
	fs := newFakeServer(t)
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	c := mlflow.NewClient(srv.URL)
	ctx := context.Background()

	// Empty batch shouldn't hit the server.
	if err := c.LogBatch(ctx, "run-1", nil, nil, nil); err != nil {
		t.Fatalf("empty batch: %v", err)
	}
	if fs.lastBatch != nil {
		t.Errorf("empty batch hit server: %v", fs.lastBatch)
	}
}

func TestGetArtifactURI(t *testing.T) {
	fs := newFakeServer(t)
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	c := mlflow.NewClient(srv.URL)
	ctx := context.Background()

	expID, _ := c.GetOrCreateExperiment(ctx, "eval/artifacts")
	run, _ := c.CreateRun(ctx, expID, "cell-with-artifacts", nil)

	uri, err := c.GetArtifactURI(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetArtifactURI: %v", err)
	}
	want := "s3://fake-mlflow-artifacts/" + expID + "/" + run.RunID + "/artifacts"
	if uri != want {
		t.Errorf("uri = %q, want %q", uri, want)
	}
}

func TestGetArtifactURIUnconfigured(t *testing.T) {
	c := mlflow.NewClient("")
	_, err := c.GetArtifactURI(context.Background(), "any-run")
	if err != mlflow.ErrNoTrackingURI {
		t.Errorf("err = %v, want ErrNoTrackingURI", err)
	}
}
