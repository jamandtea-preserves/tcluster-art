// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/datapipe"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobs"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobworker"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/metrics"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/router"
	wf "github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/workflow"
)

// RedisChecker is an optional interface for checking Redis connectivity.
type RedisChecker interface {
	Ping(ctx context.Context) error
}

// Deps holds all dependencies for the handler, using function closures
// for live-reloadable state (hot reload swaps the underlying data atomically).
type Deps struct {
	Router     *router.Router
	Workflows  func() map[string]json.RawMessage
	Manifests  func() map[string]*fingerprint.WorkflowManifest
	Advisor    func() *pool.AdvisorResponse
	PoolSpecs  func() []pool.PoolSpec
	PoolConfig func() *config.PoolConfig
	Metadata   func() map[string]*config.WorkflowMetadata
	DataPipe   datapipe.Emitter // nil-safe: no-op if unset
	Logger     *slog.Logger

	// Redis is optional. When set, healthz reports Redis connectivity.
	Redis RedisChecker

	// Job-oriented API (design doc 010). All nil/zero when disabled.
	JobStore      *jobs.Store       // nil if jobs API disabled
	JobWorker     *jobworker.Worker // nil if jobs API disabled
	S3Client      *s3.Client        // shared S3 client, nil if no S3
	ImagesBucket  string            // S3 bucket name
	EnableJobsAPI bool              // feature gate
}

type dispatcher struct {
	deps Deps
}

// New creates an http.Handler with all dispatcher routes registered.
func New(deps Deps) http.Handler {
	h := &dispatcher{
		deps: deps,
	}

	mux := http.NewServeMux()

	// Core routes (instrumented).
	mux.HandleFunc("GET /healthz", h.instrument(h.healthz))
	mux.HandleFunc("GET /workflows", h.instrument(h.listWorkflows))
	mux.HandleFunc("POST /workflows/{name}/prompt", h.instrument(h.submitPrompt))
	mux.HandleFunc("GET /workflows/{name}/history/{prompt_id}", h.instrument(h.getHistory))
	mux.HandleFunc("GET /workflows/{name}/output/{filename...}", h.instrument(h.getOutput))
	mux.HandleFunc("POST /workflows/{name}/upload", h.instrument(h.uploadImage))
	mux.HandleFunc("GET /workflows/{name}/meta", h.instrument(h.getWorkflowMeta))
	mux.HandleFunc("GET /pool-advisor", h.instrument(h.poolAdvisor))
	mux.HandleFunc("GET /pools", h.instrument(h.listPools))

	// OpenAI-compatible image API routes.
	mux.HandleFunc("POST /v1/images/generations", h.instrument(h.generateImage))
	mux.HandleFunc("POST /v1/images/edits", h.instrument(h.editImage))
	mux.HandleFunc("GET /v1/models", h.instrument(h.listModels))

	// Job-oriented API (design doc 010).
	if deps.EnableJobsAPI {
		mux.HandleFunc("POST /v1/jobs", h.instrument(h.createJob))
		mux.HandleFunc("GET /v1/jobs/{id}", h.instrument(h.getJob))
		mux.HandleFunc("GET /v1/jobs/{id}/outputs/{index}", h.instrument(h.getJobOutput))
		mux.HandleFunc("DELETE /v1/jobs/{id}", h.instrument(h.cancelJob))
	}

	// Prometheus metrics endpoint.
	mux.Handle("GET /metrics", promhttp.Handler())

	return mux
}

func (d *dispatcher) healthz(w http.ResponseWriter, r *http.Request) {
	resp := map[string]string{"status": "ok"}
	if d.deps.Redis != nil {
		if err := d.deps.Redis.Ping(r.Context()); err != nil {
			resp["redis"] = "unavailable"
		} else {
			resp["redis"] = "ok"
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *dispatcher) listWorkflows(w http.ResponseWriter, r *http.Request) {
	workflows := d.deps.Workflows()
	names := make([]WorkflowInfo, 0, len(workflows))
	for name := range workflows {
		names = append(names, WorkflowInfo{Name: name})
	}
	sort.Slice(names, func(i, j int) bool { return names[i].Name < names[j].Name })
	writeJSON(w, http.StatusOK, names)
}

func (d *dispatcher) getWorkflowMeta(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	metadata := d.deps.Metadata()
	meta, ok := metadata[name]
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "no metadata for workflow: " + name})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (d *dispatcher) submitPrompt(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := r.PathValue("name")
	workflows := d.deps.Workflows()
	if _, ok := workflows[name]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "workflow not found: " + name})
		return
	}

	if d.deps.PoolConfig().Policy == "none" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pools configured"})
		return
	}

	if msg := d.requirePeakVRAM(name); msg != "" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: msg})
		return
	}

	ctx, span := otel.Tracer("dispatcher").Start(ctx, "submitPrompt")
	defer span.End()
	span.SetAttributes(attribute.String("comfyui.workflow", name))

	wait := r.URL.Query().Get("wait") == "true"
	span.SetAttributes(attribute.Bool("comfyui.wait", wait))

	var req PromptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid request body: " + err.Error()})
		return
	}

	// If jobs API is enabled, route through the job system.
	if d.deps.EnableJobsAPI {
		d.submitPromptViaJob(ctx, w, name, req, wait, span)
		return
	}

	// Legacy direct-to-pod path (fallback when jobs API is off).
	d.submitPromptLegacy(ctx, w, name, req, wait, span)
}

// submitPromptViaJob creates a job internally and optionally waits for it.
func (d *dispatcher) submitPromptViaJob(ctx context.Context, w http.ResponseWriter, name string, req PromptRequest, wait bool, span interface{ SetAttributes(...attribute.KeyValue) }) {
	inputsJSON, err := json.Marshal(req.Inputs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "failed to marshal inputs: " + err.Error()})
		return
	}

	job, err := d.submitAndWaitJob(ctx, jobRequest{
		workflow: name,
		inputs:   inputsJSON,
		wait:     wait,
	})
	if err != nil {
		d.deps.Logger.Error("job failed", "workflow", name, "error", err)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "prompt execution failed: " + err.Error()})
		return
	}

	resp := PromptResponse{
		PromptID: job.ComfyUIPromptID,
		Status:   string(job.Status),
		Pod:      job.PodIP, // pin downstream /output fetches to producing pod (design doc 014 §1)
	}

	// If we didn't wait, use the job ID as the prompt_id (ComfyUI prompt_id
	// isn't known yet) and status is "queued".
	if !wait {
		resp.PromptID = job.ID
		resp.Status = "queued"
	}

	if job.Status == jobs.StatusCompleted && len(job.RawComfyUIHistory) > 0 {
		// Extract outputs from the raw history to match legacy response shape.
		outputs := extractOutputsFromHistory(job.ComfyUIPromptID, job.RawComfyUIHistory)
		resp.Outputs = filterOutputs(outputs)
		resp.Status = "completed"
	} else if jobs.IsTerminal(job.Status) && job.Status != jobs.StatusCompleted {
		resp.Status = "error"
	}

	writeJSON(w, http.StatusOK, resp)
}

// submitPromptLegacy is the original direct-to-pod flow, used when jobs API is disabled.
func (d *dispatcher) submitPromptLegacy(ctx context.Context, w http.ResponseWriter, name string, req PromptRequest, wait bool, span interface{ SetAttributes(...attribute.KeyValue) }) {
	client, err := d.deps.Router.ClientForWorkflow(ctx, name)
	if err != nil {
		d.deps.Logger.Error("no pool available for workflow", "workflow", name, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pool available for workflow: " + name})
		return
	}

	if metadata := d.deps.Metadata(); metadata != nil {
		if meta, ok := metadata[name]; ok {
			ensureRandomSeed(meta, req.Inputs)
		}
	}

	workflows := d.deps.Workflows()
	merged, err := mergeInputs(workflows[name], req.Inputs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to merge inputs: " + err.Error()})
		return
	}

	promptID, err := client.QueuePrompt(ctx, merged)
	if err != nil {
		metrics.RecordBackendError(d.deps.Router.PoolForWorkflow(name), "prompt")
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to queue prompt: " + err.Error()})
		return
	}

	resp := PromptResponse{PromptID: promptID, Status: "queued"}

	if wait {
		outputs, status, _, err := pollForCompletionCounted(ctx, client, promptID)
		if err != nil {
			resp.Status = "error"
		} else {
			resp.Status = status
			resp.Outputs = filterOutputs(outputs)
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (d *dispatcher) getHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := r.PathValue("name")
	workflows := d.deps.Workflows()
	if _, ok := workflows[name]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "workflow not found: " + name})
		return
	}

	promptID := r.PathValue("prompt_id")
	ctx, span := otel.Tracer("dispatcher").Start(ctx, "getHistory")
	defer span.End()
	span.SetAttributes(
		attribute.String("comfyui.workflow", name),
		attribute.String("comfyui.prompt_id", promptID),
	)

	client, err := d.deps.Router.ClientForWorkflow(ctx, name)
	if err != nil {
		d.deps.Logger.Error("no pool available for workflow", "workflow", name, "error", err)
		span.SetStatus(codes.Error, err.Error())
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pool available for workflow: " + name})
		return
	}
	span.SetAttributes(attribute.String("comfyui.pool", d.deps.Router.PoolForWorkflow(name)))

	history, err := client.GetHistory(ctx, promptID)
	if err != nil {
		d.deps.Logger.Error("failed to get history", "prompt_id", promptID, "error", err)
		metrics.RecordBackendError(d.deps.Router.PoolForWorkflow(name), "history")
		span.SetStatus(codes.Error, err.Error())
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to get history: " + err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(history)
}

func (d *dispatcher) getOutput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := r.PathValue("name")
	workflows := d.deps.Workflows()
	if _, ok := workflows[name]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "workflow not found: " + name})
		return
	}

	filename := r.PathValue("filename")
	pinPod := r.URL.Query().Get("pod")
	ctx, span := otel.Tracer("dispatcher").Start(ctx, "getOutput")
	defer span.End()
	span.SetAttributes(
		attribute.String("comfyui.workflow", name),
		attribute.String("comfyui.filename", filename),
		attribute.String("comfyui.pin_pod", pinPod),
	)

	var client *comfyui.Client
	if pinPod != "" {
		// Pinned fetch: route directly to the pod that produced this output,
		// using the IP that submitPromptViaJob returned in the prompt response.
		// Prevents the wrong-pod-fetch silent-corruption class described in
		// design doc 014 §1 — on a multi-replica pool, re-resolving via
		// Router.ClientForWorkflow may land on a sibling pod that holds a
		// same-named file from an earlier run.
		//
		// The pod must be one the router currently has in this workflow's
		// pool. If it has gone, the file has gone with it: return an error
		// rather than reading a same-named file from another replica.
		if !isValidPinPod(pinPod) {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid pod parameter"})
			return
		}
		pinned, err := d.deps.Router.ClientForPod(name, pinPod)
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "pod not found in this workflow's pool: " + pinPod})
			return
		}
		client = pinned
	} else {
		routed, err := d.deps.Router.ClientForWorkflow(ctx, name)
		if err != nil {
			d.deps.Logger.Error("no pool available for workflow", "workflow", name, "error", err)
			span.SetStatus(codes.Error, err.Error())
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pool available for workflow: " + name})
			return
		}
		client = routed
	}
	span.SetAttributes(attribute.String("comfyui.pool", d.deps.Router.PoolForWorkflow(name)))

	body, contentType, err := client.GetOutput(ctx, filename)
	if err != nil {
		d.deps.Logger.Error("failed to get output", "filename", filename, "error", err)
		metrics.RecordBackendError(d.deps.Router.PoolForWorkflow(name), "output")
		span.SetStatus(codes.Error, err.Error())
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to get output: " + err.Error()})
		return
	}
	defer body.Close()

	w.Header().Set("Content-Type", contentType)
	io.Copy(w, body)
}

// uploadImage handles POST /workflows/{name}/upload.
// It proxies an image upload to ComfyUI's /upload/image endpoint, returning
// the filename as stored by ComfyUI. This allows native API callers to upload
// images before submitting a prompt that references them by filename.
//
// Request: multipart/form-data with an "image" field containing the file.
// Response: {"name": "uploaded_filename.png", "subfolder": "", "type": "input"}
func (d *dispatcher) uploadImage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	workflows := d.deps.Workflows()
	if _, ok := workflows[name]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "workflow not found: " + name})
		return
	}

	if d.deps.PoolConfig().Policy == "none" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pools configured"})
		return
	}

	client, err := d.deps.Router.ClientForWorkflow(r.Context(), name)
	if err != nil {
		d.deps.Logger.Error("no pool available for workflow", "workflow", name, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pool available for workflow: " + name})
		return
	}

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid multipart form: " + err.Error()})
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing image field: " + err.Error()})
		return
	}
	defer file.Close()

	uploadedName, err := client.UploadImage(r.Context(), header.Filename, file)
	if err != nil {
		d.deps.Logger.Error("failed to upload image", "workflow", name, "error", err)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to upload image: " + err.Error()})
		return
	}

	d.deps.Logger.Info("image uploaded via native API",
		"workflow", name,
		"original_name", header.Filename,
		"comfyui_name", uploadedName,
	)

	writeJSON(w, http.StatusOK, map[string]string{
		"name":      uploadedName,
		"subfolder": "",
		"type":      "input",
	})
}

func (d *dispatcher) poolAdvisor(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, d.deps.Advisor())
}

func (d *dispatcher) listPools(w http.ResponseWriter, r *http.Request) {
	specs := d.deps.PoolSpecs()
	pools := make([]PoolStatus, 0, len(specs))
	for _, s := range specs {
		pools = append(pools, PoolStatus{
			Name:        s.Name,
			Checkpoints: s.Checkpoints,
			Workflows:   s.Workflows,
			MinReplicas: s.MinReplicas,
			MaxReplicas: s.MaxReplicas,
			PeakVRAMMib: s.PeakVRAMMib,
			VRAMSource:  s.VRAMSource,
		})
	}
	writeJSON(w, http.StatusOK, pools)
}

// requirePeakVRAM returns a structured error message if the named workflow
// has no resources.peak_vram_mib annotation in its meta file (i.e., the
// manifest's PeakVRAMMib is 0 after metadata injection), or returns an
// empty string if the workflow is safe to serve. See tcluster design doc 015
// Decision 7 and TC-015-10.
func (d *dispatcher) requirePeakVRAM(workflowName string) string {
	manifests := d.deps.Manifests()
	if manifests == nil {
		return ""
	}
	m, ok := manifests[workflowName]
	if !ok {
		return ""
	}
	if m.PeakVRAMMib > 0 {
		return ""
	}
	return "workflow '" + workflowName + "' missing peak_vram_mib annotation — add resources.peak_vram_mib to " + workflowName + ".meta.json"
}

// emitRecord sends a completion record to the data pipeline if configured.
func (d *dispatcher) emitRecord(rec datapipe.CompletionRecord) {
	if d.deps.DataPipe != nil {
		d.deps.DataPipe.Emit(rec)
	}
}

// pollForCompletionCounted polls GetHistory every 1s up to 120s until the prompt
// completes. Returns the outputs, final status, poll count, and any error.
func pollForCompletionCounted(ctx context.Context, client *comfyui.Client, promptID string) (json.RawMessage, string, int, error) {
	ctx, span := otel.Tracer("dispatcher").Start(ctx, "pollForCompletion")
	defer span.End()
	span.SetAttributes(attribute.String("comfyui.prompt_id", promptID))

	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	pollCount := 0
	for {
		select {
		case <-ctx.Done():
			span.SetAttributes(attribute.Int("comfyui.poll_count", pollCount))
			span.SetStatus(codes.Error, ctx.Err().Error())
			return nil, "error", pollCount, ctx.Err()
		case <-ticker.C:
			pollCount++
			history, err := client.GetHistory(ctx, promptID)
			if err != nil {
				span.SetAttributes(attribute.Int("comfyui.poll_count", pollCount))
				span.SetStatus(codes.Error, err.Error())
				return nil, "error", pollCount, err
			}

			// ComfyUI history response is {promptID: {status: {completed: bool, ...}, outputs: {...}}}.
			var historyMap map[string]struct {
				Status struct {
					Completed bool   `json:"completed"`
					StatusStr string `json:"status_str"`
				} `json:"status"`
				Outputs json.RawMessage `json:"outputs"`
			}
			if err := json.Unmarshal(history, &historyMap); err != nil {
				continue // Not ready yet or unexpected format.
			}

			entry, ok := historyMap[promptID]
			if !ok {
				continue // Not in history yet, still queued/running.
			}

			if entry.Status.Completed {
				span.SetAttributes(
					attribute.Int("comfyui.poll_count", pollCount),
					attribute.String("comfyui.status", "completed"),
				)
				return entry.Outputs, "completed", pollCount, nil
			}

			if entry.Status.StatusStr == "error" {
				span.SetAttributes(
					attribute.Int("comfyui.poll_count", pollCount),
					attribute.String("comfyui.status", "error"),
				)
				return entry.Outputs, "error", pollCount, nil
			}
		}
	}
}

// jobRequest carries the parameters for submitAndWaitJob.
type jobRequest struct {
	workflow string
	inputs   json.RawMessage   // node-override JSON blob
	files    map[string][]byte // optional uploaded files keyed by client filename
	labels   map[string]string // optional labels for Bento events
	wait     bool              // if false, return immediately after enqueue
}

// submitAndWaitJob creates a job, enqueues it, and optionally polls until terminal.
// Returns the job record. If wait is false, returns immediately after enqueue
// (job will be in accepted state, ComfyUI prompt_id not yet known).
func (d *dispatcher) submitAndWaitJob(ctx context.Context, req jobRequest) (*jobs.Job, error) {
	manifests := d.deps.Manifests()
	manifest := manifests[req.workflow]
	sha256 := ""
	if manifest != nil {
		sha256 = manifest.Sha256
	}

	labelsJSON := json.RawMessage("{}")
	if len(req.labels) > 0 {
		if b, err := json.Marshal(req.labels); err == nil {
			labelsJSON = b
		}
	}

	now := time.Now().UTC()
	job := &jobs.Job{
		ID:             newUUID(),
		Workflow:       req.workflow,
		WorkflowSHA256: sha256,
		Status:         jobs.StatusAccepted,
		InputsJSON:     req.inputs,
		LabelsJSON:     labelsJSON,
		CreatedAt:      now,
		DeadlineAt:     now.Add(time.Duration(jobs.DefaultDeadlineSeconds) * time.Second),
	}

	if err := d.deps.JobStore.Create(ctx, job); err != nil {
		return nil, fmt.Errorf("create job: %w", err)
	}

	if len(req.files) > 0 {
		d.deps.JobWorker.StoreFiles(job.ID, req.files)
	}
	d.deps.JobWorker.Enqueue(job.ID)

	if !req.wait {
		return job, nil
	}

	// Poll Redis until the job reaches a terminal state.
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	deadline := job.DeadlineAt.Add(5 * time.Second) // small grace past job deadline
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timed out waiting for job %s", job.ID)
			}
			updated, err := d.deps.JobStore.Get(ctx, job.ID)
			if err != nil {
				continue
			}
			if jobs.IsTerminal(updated.Status) {
				return updated, nil
			}
		}
	}
}

// extractOutputsFromHistory pulls the outputs field from a ComfyUI history
// response for a given prompt ID. Returns the raw outputs JSON.
func extractOutputsFromHistory(promptID string, history json.RawMessage) json.RawMessage {
	var top map[string]struct {
		Outputs json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(history, &top); err != nil {
		return nil
	}
	entry, ok := top[promptID]
	if !ok {
		return nil
	}
	return entry.Outputs
}

// mergeInputs delegates to workflow.MergeInputs.
var mergeInputs = wf.MergeInputs

// isValidPinPod checks the form of the ?pod= query parameter on /output
// requests: a bare IP (v4 or v6), as returned in the prompt response. It is a
// first filter only; Router.ClientForPod then requires the IP to be a pod in
// the workflow's pool, so the dispatcher never connects to an address a
// caller chose.
func isValidPinPod(v string) bool {
	if v == "" || len(v) > 64 {
		return false
	}
	return net.ParseIP(v) != nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// instrument wraps a handler with Prometheus metric collection.
func (d *dispatcher) instrument(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := metrics.NewStatusWriter(w)
		next(sw, r)

		workflow := r.PathValue("name")
		poolName := ""
		if workflow != "" {
			poolName = d.deps.Router.PoolForWorkflow(workflow)
		}
		metrics.RecordRequest(poolName, workflow, r.Method, sw.Status, time.Since(start))
	}
}
