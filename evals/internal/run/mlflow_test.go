// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/mlflow"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/run"
)

// TestTrackerNoOpWhenUnconfigured verifies the tracker gracefully
// degrades when MLflow is not configured; the run orchestrator
// relies on every Tracker method being safe to call with a nil
// client.
func TestTrackerNoOpWhenUnconfigured(t *testing.T) {
	tr := run.NewTracker(nil, nil)
	if tr.Active() {
		t.Error("Active() should be false when client is nil")
	}

	// All methods must be safe to call. Nothing to assert beyond
	// "doesn't panic."
	ctx := context.Background()
	r := &run.Run{ID: "r1"}
	tr.StartParent(ctx, r)
	tr.StartCell(ctx, &run.Cell{ID: "c1"}, "runname")
	tr.FinalizeCell(ctx, &run.Cell{ID: "c1"}, run.CellOutputPaths{LocalPath: "/tmp/x"})
	tr.FinalizeParent(ctx, r, nil)
	if hit, ok := tr.LookupCacheHit(ctx, "nope"); ok || hit.LocalPath != "" || hit.SHA256 != "" {
		t.Errorf("LookupCacheHit without client should return empty/false, got %+v %v", hit, ok)
	}
}

// TestTrackerCacheHit builds a mock MLflow server + a real file on
// disk, confirms the tracker finds and validates the prior run's
// output.
func TestTrackerCacheHit(t *testing.T) {
	tmp := t.TempDir()
	cachedPath := filepath.Join(tmp, "prior-output.png")
	if err := os.WriteFile(cachedPath, []byte("cached bytes"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	// Mock MLflow: experiments/search returns one exp; runs/search
	// returns a matching run only when the filter matches our cell_id;
	// runs/get returns a FINISHED run with our output.local_path param.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/2.0/mlflow/experiments/search", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"experiments": []map[string]any{{"experiment_id": "1"}},
		})
	})
	mux.HandleFunc("/api/2.0/mlflow/runs/search", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Filter string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !strings.Contains(body.Filter, "abc123") {
			writeJSON(w, map[string]any{"runs": []any{}})
			return
		}
		writeJSON(w, map[string]any{
			"runs": []map[string]any{{
				"info": map[string]any{"run_id": "r-prior", "experiment_id": "1"},
			}},
		})
	})
	mux.HandleFunc("/api/2.0/mlflow/runs/get", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"run": map[string]any{
				"info": map[string]any{"run_id": "r-prior", "status": "FINISHED"},
				"data": map[string]any{
					"metrics": []any{},
					"params": []map[string]any{
						{"key": "output.local_path", "value": cachedPath},
						{"key": "output.sha256", "value": "deadbeef"},
						{"key": "output.latency_ms", "value": "6789"},
					},
					"tags": []any{},
				},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tr := run.NewTracker(mlflow.NewClient(srv.URL), nil)
	ctx := context.Background()

	hit, ok := tr.LookupCacheHit(ctx, "abc123")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if hit.LocalPath != cachedPath {
		t.Errorf("LocalPath = %q, want %q", hit.LocalPath, cachedPath)
	}
	if hit.SHA256 != "deadbeef" {
		t.Errorf("SHA256 = %q, want deadbeef", hit.SHA256)
	}
	if hit.LatencyMS != 6789 {
		t.Errorf("LatencyMS = %d, want 6789 (preserved from prior run's output.latency_ms param)", hit.LatencyMS)
	}

	// Missing cell_id → no hit.
	if _, ok := tr.LookupCacheHit(ctx, "nothere"); ok {
		t.Error("expected no hit for absent cell_id")
	}

	// File missing on disk: still a hit if an S3 URI is present (the
	// cross-machine cache path). LocalPath is cleared internally.
	_ = os.Remove(cachedPath)
	hit2, ok := tr.LookupCacheHit(ctx, "abc123")
	if ok {
		// This prior run logged no S3 URI (the mock returns none), so
		// ok should be false too.
		if hit2.LocalPath != "" {
			t.Errorf("expected LocalPath cleared after file disappears, got %q", hit2.LocalPath)
		}
	}
}

// TestTrackerCacheHitS3Only verifies the cross-machine path: prior
// run logged output.s3_uri (but no local_path, or local_path file is
// gone); the hit is still usable and carries the s3:// URI through
// to the caller.
func TestTrackerCacheHitS3Only(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/2.0/mlflow/experiments/search", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"experiments": []map[string]any{{"experiment_id": "1"}},
		})
	})
	mux.HandleFunc("/api/2.0/mlflow/runs/search", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Filter string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !strings.Contains(body.Filter, "xyz999") {
			writeJSON(w, map[string]any{"runs": []any{}})
			return
		}
		writeJSON(w, map[string]any{
			"runs": []map[string]any{{
				"info": map[string]any{"run_id": "r-remote", "experiment_id": "1"},
			}},
		})
	})
	mux.HandleFunc("/api/2.0/mlflow/runs/get", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"run": map[string]any{
				"info": map[string]any{"run_id": "r-remote", "status": "FINISHED"},
				"data": map[string]any{
					"metrics": []any{},
					"params": []map[string]any{
						// No local_path: the prior run happened on
						// another machine.
						{"key": "output.s3_uri", "value": "s3://bkt/runs/r-remote/cells/xyz/output.png"},
						{"key": "output.sha256", "value": "cafef00d"},
						{"key": "output.latency_ms", "value": "4242"},
					},
					"tags": []any{},
				},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tr := run.NewTracker(mlflow.NewClient(srv.URL), nil)
	hit, ok := tr.LookupCacheHit(context.Background(), "xyz999")
	if !ok {
		t.Fatal("expected cache hit via S3-only path")
	}
	if hit.LocalPath != "" {
		t.Errorf("LocalPath = %q, want empty", hit.LocalPath)
	}
	if hit.S3URI != "s3://bkt/runs/r-remote/cells/xyz/output.png" {
		t.Errorf("S3URI = %q", hit.S3URI)
	}
	if hit.SHA256 != "cafef00d" || hit.LatencyMS != 4242 {
		t.Errorf("metadata lost: sha=%q latency=%d", hit.SHA256, hit.LatencyMS)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// TestTrackerLogArtifactFile verifies the artifact-upload path:
// tracker resolves the run's artifact URI from MLflow, reads the
// local file, and PUTs to the MLflow artifact-proxy endpoint with
// the correct Content-Type.
func TestTrackerLogArtifactFile(t *testing.T) {
	tmp := t.TempDir()
	localPath := filepath.Join(tmp, "output.png")
	if err := os.WriteFile(localPath, []byte("\x89PNG\x00fake-png-bytes"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	// Mock MLflow: serves runs/get + accepts the proxy PUT.
	var captured struct {
		path        string
		contentType string
		body        []byte
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/2.0/mlflow/runs/get", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"run": map[string]any{
				"info": map[string]any{
					"run_id":       r.URL.Query().Get("run_id"),
					"status":       "RUNNING",
					"artifact_uri": "mlflow-artifacts:/42/r-cell-1/artifacts",
				},
				"data": map[string]any{"metrics": []any{}, "params": []any{}, "tags": []any{}},
			},
		})
	})
	mux.HandleFunc("/api/2.0/mlflow-artifacts/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		captured.path = r.URL.Path
		captured.contentType = r.Header.Get("Content-Type")
		captured.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tr := run.NewTracker(mlflow.NewClient(srv.URL), nil)
	tr.LogArtifactFile(context.Background(), "r-cell-1", localPath, "output.png")

	wantPath := "/api/2.0/mlflow-artifacts/artifacts/42/r-cell-1/artifacts/output.png"
	if captured.path != wantPath {
		t.Errorf("path = %q, want %q", captured.path, wantPath)
	}
	if captured.contentType != "image/png" {
		t.Errorf("content-type = %q, want image/png", captured.contentType)
	}
	if string(captured.body) != "\x89PNG\x00fake-png-bytes" {
		t.Errorf("body mismatch: %q", captured.body)
	}
}

// TestDatasetDigestDeterministicAndOrderIndependent pins the formula:
// manifest bytes plus sorted (entry_id, digest) pairs. Same inputs give
// the same digest; input order does not matter.
func TestDatasetDigestDeterministicAndOrderIndependent(t *testing.T) {
	manifest := []byte("id: set-1\nversion: 1\n")
	a := []run.EntrySHAPair{
		{ID: "alpha", SHA256: "aaa"},
		{ID: "bravo", SHA256: "bbb"},
		{ID: "charlie", SHA256: "ccc"},
	}
	b := []run.EntrySHAPair{
		{ID: "charlie", SHA256: "ccc"},
		{ID: "alpha", SHA256: "aaa"},
		{ID: "bravo", SHA256: "bbb"},
	}
	da := run.ComputeDatasetDigestForTest(manifest, a)
	db := run.ComputeDatasetDigestForTest(manifest, b)
	if da == "" {
		t.Fatal("digest empty")
	}
	if da != db {
		t.Errorf("digest order-sensitive: %q vs %q", da, db)
	}

	// A changed entry sha must change the digest.
	c := []run.EntrySHAPair{
		{ID: "alpha", SHA256: "zzz"}, // mutated
		{ID: "bravo", SHA256: "bbb"},
		{ID: "charlie", SHA256: "ccc"},
	}
	dc := run.ComputeDatasetDigestForTest(manifest, c)
	if dc == da {
		t.Errorf("digest didn't track entry content change: %q == %q", dc, da)
	}

	// A changed manifest must also change the digest.
	manifest2 := []byte("id: set-1\nversion: 2\n")
	dd := run.ComputeDatasetDigestForTest(manifest2, a)
	if dd == da {
		t.Error("digest didn't track manifest change")
	}
}

func TestTrackerLogArtifactFileNoMLflowIsNoop(t *testing.T) {
	tmp := t.TempDir()
	localPath := filepath.Join(tmp, "output.png")
	_ = os.WriteFile(localPath, []byte("x"), 0o644)

	tr := run.NewTracker(nil, nil) // no client → inactive
	// Must not panic or error.
	tr.LogArtifactFile(context.Background(), "r-1", localPath, "output.png")
}
