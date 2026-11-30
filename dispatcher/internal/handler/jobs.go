// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobs"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobworker"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/metrics"
)

// newUUID generates a v4 UUID using crypto/rand.
func newUUID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	buf[6] = (buf[6] & 0x0f) | 0x40 // version 4
	buf[8] = (buf[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}

// createJob handles POST /v1/jobs.
func (d *dispatcher) createJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid multipart form: " + err.Error()})
		return
	}

	// --- required: workflow ---
	workflowName := r.FormValue("workflow")
	if workflowName == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing required field: workflow"})
		return
	}

	// --- required: inputs (must be valid JSON) ---
	inputsStr := r.FormValue("inputs")
	if inputsStr == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing required field: inputs"})
		return
	}
	if !json.Valid([]byte(inputsStr)) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "inputs is not valid JSON"})
		return
	}
	inputsJSON := json.RawMessage(inputsStr)

	// --- optional: labels (validate JSON, cap size) ---
	var labelsJSON []byte
	if labelsStr := r.FormValue("labels"); labelsStr != "" {
		if !json.Valid([]byte(labelsStr)) {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "labels is not valid JSON"})
			return
		}
		if len(labelsStr) > 4096 {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "labels exceeds 4096 bytes"})
			return
		}
		labelsJSON = []byte(labelsStr)
	} else {
		labelsJSON = []byte("{}")
	}

	// --- optional: deadline_seconds (default 300, cap 600) ---
	deadlineSec := 300
	if ds := r.FormValue("deadline_seconds"); ds != "" {
		parsed, err := strconv.Atoi(ds)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "deadline_seconds must be an integer"})
			return
		}
		deadlineSec = parsed
		if deadlineSec > 600 {
			deadlineSec = 600
		}
	}

	// --- optional: idempotency_key ---
	idempotencyKey := r.FormValue("idempotency_key")

	// pin_pod (run on a caller-chosen pod) was removed for publication: the
	// worker used it as a network destination without checking it belonged
	// to the workflow's pool. Reject it rather than silently ignore it.
	if r.FormValue("pin_pod") != "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "pin_pod is not supported"})
		return
	}

	// --- validate workflow exists ---
	manifests := d.deps.Manifests()
	manifest, ok := manifests[workflowName]
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "unknown workflow: " + workflowName})
		return
	}

	// --- extract file parts ---
	files := make(map[string][]byte)
	if r.MultipartForm != nil && r.MultipartForm.File != nil {
		for _, fh := range r.MultipartForm.File["file"] {
			f, err := fh.Open()
			if err != nil {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "failed to read file: " + fh.Filename + ": " + err.Error()})
				return
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "failed to read file: " + fh.Filename + ": " + err.Error()})
				return
			}
			files[fh.Filename] = data
		}
	}

	// --- scan for $file placeholders and validate ---
	referenced, err := jobworker.ScanFilePlaceholders(inputsJSON)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "failed to scan file placeholders: " + err.Error()})
		return
	}
	for _, name := range referenced {
		if _, ok := files[name]; !ok {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "inputs reference file " + strconv.Quote(name) + " but it was not uploaded"})
			return
		}
	}

	// --- build job ---
	now := time.Now().UTC()
	job := jobs.Job{
		ID:             newUUID(),
		Status:         jobs.StatusAccepted,
		Workflow:       workflowName,
		WorkflowSHA256: manifest.Sha256,
		InputsJSON:     inputsJSON,
		LabelsJSON:     labelsJSON,
		CreatedAt:      now,
		DeadlineAt:     now.Add(time.Duration(deadlineSec) * time.Second),
		IdempotencyKey: idempotencyKey,
	}

	// --- persist ---
	if err := d.deps.JobStore.Create(ctx, &job); err != nil {
		var replay jobs.ErrIdempotencyReplay
		if errors.As(err, &replay) {
			existing, getErr := d.deps.JobStore.Get(ctx, replay.ExistingJobID)
			if getErr != nil {
				writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "idempotency replay but failed to fetch existing job: " + getErr.Error()})
				return
			}
			writeJSON(w, http.StatusAccepted, existing)
			return
		}
		var conflict jobs.ErrIdempotencyConflict
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, ErrorResponse{Error: conflict.Error()})
			return
		}
		d.deps.Logger.Error("failed to create job", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "failed to create job"})
		return
	}

	// --- store files and enqueue ---
	if len(files) > 0 {
		d.deps.JobWorker.StoreFiles(job.ID, files)
	}
	d.deps.JobWorker.Enqueue(job.ID)

	// --- metrics ---
	metrics.JobsTotal.WithLabelValues(job.Workflow, "created").Inc()
	// NOTE: JobsActive is managed by the worker goroutine (Inc on
	// execute start, Dec on defer). Do NOT Inc here — that caused a
	// +1-per-job gauge leak because only the worker Dec'd.

	// --- respond ---
	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id":     job.ID,
		"status":     "accepted",
		"self":       "/v1/jobs/" + job.ID,
		"deadline":   job.DeadlineAt,
		"created_at": job.CreatedAt,
	})
}

// getJob handles GET /v1/jobs/{id}.
func (d *dispatcher) getJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")

	job, err := d.deps.JobStore.Get(ctx, id)
	if err != nil {
		if errors.Is(err, jobs.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "job not found"})
			return
		}
		d.deps.Logger.Error("failed to get job", "job_id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		return
	}

	writeJSON(w, http.StatusOK, job)
}

// getJobOutput handles GET /v1/jobs/{id}/outputs/{index}.
func (d *dispatcher) getJobOutput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	indexStr := r.PathValue("index")

	index, err := strconv.Atoi(indexStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "index must be an integer"})
		return
	}

	job, err := d.deps.JobStore.Get(ctx, id)
	if err != nil {
		if errors.Is(err, jobs.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "job not found"})
			return
		}
		d.deps.Logger.Error("failed to get job", "job_id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		return
	}

	if job.Status != jobs.StatusCompleted {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "job not completed"})
		return
	}

	if index < 0 || index >= len(job.OutputArtifacts) {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "output index out of range"})
		return
	}

	artifact := job.OutputArtifacts[index]
	s3URI := artifact.S3URI

	// Parse s3://bucket/key
	if !strings.HasPrefix(s3URI, "s3://") {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "invalid S3 URI"})
		return
	}
	withoutScheme := s3URI[len("s3://"):]
	slashIdx := strings.Index(withoutScheme, "/")
	if slashIdx < 0 {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "invalid S3 URI"})
		return
	}
	bucket := withoutScheme[:slashIdx]
	key := withoutScheme[slashIdx+1:]

	out, err := d.deps.S3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &bucket,
		Key:    &key,
	})
	if err != nil {
		d.deps.Logger.Error("failed to get object from S3", "job_id", id, "key", key, "error", err)
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to retrieve output"})
		return
	}
	defer out.Body.Close()

	// Derive content type from format.
	contentType := "application/octet-stream"
	switch artifact.Format {
	case "png":
		contentType = "image/png"
	case "jpg", "jpeg":
		contentType = "image/jpeg"
	case "webp":
		contentType = "image/webp"
	case "gif":
		contentType = "image/gif"
	}
	if out.ContentType != nil && *out.ContentType != "" {
		contentType = *out.ContentType
	}

	w.Header().Set("Content-Type", contentType)
	io.Copy(w, out.Body)
}

// cancelJob handles DELETE /v1/jobs/{id}.
func (d *dispatcher) cancelJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")

	job, err := d.deps.JobStore.Get(ctx, id)
	if err != nil {
		if errors.Is(err, jobs.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "job not found"})
			return
		}
		d.deps.Logger.Error("failed to get job", "job_id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		return
	}

	if jobs.IsTerminal(job.Status) {
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: "job already in terminal state"})
		return
	}

	if err := d.deps.JobStore.Transition(ctx, id, job.Status, jobs.StatusCancelled, nil); err != nil {
		d.deps.Logger.Error("failed to cancel job", "job_id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to cancel job"})
		return
	}

	d.deps.JobWorker.CancelJob(id)

	writeJSON(w, http.StatusOK, map[string]any{
		"job_id": id,
		"status": "cancelled",
	})
}
