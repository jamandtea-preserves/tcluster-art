// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
)

// TestJobsAPIRoundTrip runs the backend against an httptest stand-in
// for the dispatcher's /v1/jobs API: multipart submit (with a file
// part), poll, fetch.
func TestJobsAPIRoundTrip(t *testing.T) {
	var gotKey, gotWorkflow, gotFile string
	var gotInputs map[string]map[string]any
	polls := 0

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-API-Key")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		gotWorkflow = r.FormValue("workflow")
		_ = json.Unmarshal([]byte(r.FormValue("inputs")), &gotInputs)
		if fhs := r.MultipartForm.File["file"]; len(fhs) == 1 {
			gotFile = fhs[0].Filename
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"job_id": "job-1", "status": "queued"})
	})
	mux.HandleFunc("GET /v1/jobs/job-1", func(w http.ResponseWriter, r *http.Request) {
		polls++
		status := "running"
		var outputs []any
		if polls > 1 {
			status = "completed"
			outputs = []any{map[string]any{"index": 0, "kind": "image", "format": "png"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": "job-1", "workflow": gotWorkflow, "status": status,
			"workflow_sha256": "abc", "effective_seed": 11, "outputs": outputs,
		})
	})
	mux.HandleFunc("GET /v1/jobs/job-1/outputs/0", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "png-bytes")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := comfyui.NewJobsAPIDispatcher(srv.URL+"/", "secret")
	b := comfyui.NewBackendWithParams(d, comfyui.Params{
		Workflow: "image-edit",
		Inputs: map[string]map[string]any{
			"6":  {"text": "{{prompt}}"},
			"10": {"image": "{{input_image}}"},
		},
	}).WithPollInterval(time.Millisecond)

	e := &entry.Entry{ID: "e", Prompt: "a teapot"}
	cfg := backend.Config{InputImages: []backend.InputImage{{Bytes: []byte("img"), Filename: "in.png", ContentType: "image/png"}}}
	out, err := b.Generate(context.Background(), e, cfg)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if string(out.Bytes) != "png-bytes" || out.ProviderJobID != "job-1" {
		t.Errorf("output = %q / %q", out.Bytes, out.ProviderJobID)
	}
	if gotKey != "secret" {
		t.Errorf("X-API-Key = %q", gotKey)
	}
	if gotWorkflow != "image-edit" || gotInputs["6"]["text"] != "a teapot" {
		t.Errorf("submitted workflow=%q inputs=%v", gotWorkflow, gotInputs)
	}
	if gotFile != "input-0.png" {
		t.Errorf("uploaded file = %q", gotFile)
	}
	if out.Metadata["workflow_sha256"] != "abc" {
		t.Errorf("metadata = %v", out.Metadata)
	}
}

func TestJobsAPIOmitsEmptyKey(t *testing.T) {
	var sawHeader bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawHeader = r.Header["X-Api-Key"]
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	d := comfyui.NewJobsAPIDispatcher(srv.URL, "")
	if _, err := d.Get(context.Background(), "nope"); err == nil {
		t.Error("expected not-found error")
	}
	if sawHeader {
		t.Error("X-API-Key must not be sent when no key is configured")
	}
}
