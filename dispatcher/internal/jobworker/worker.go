// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package jobworker implements the background worker that executes jobs
// from the job-oriented dispatcher API (design doc 010).
package jobworker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobs"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/metrics"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/router"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/workflow"
)

// Config holds all dependencies for the job worker.
type Config struct {
	Store       *jobs.Store
	Router      *router.Router
	S3Client    *s3.Client
	Bucket      string
	Workflows   func() map[string]json.RawMessage
	Metadata    func() map[string]*config.WorkflowMetadata
	Manifests   func() map[string]*fingerprint.WorkflowManifest
	Concurrency int
	Logger      *slog.Logger
}

// Worker executes jobs from a buffered channel using a pool of goroutines.
type Worker struct {
	cfg     Config
	ch      chan string
	files   sync.Map // jobID -> map[string][]byte
	cancels sync.Map // jobID -> context.CancelFunc
}

// New creates a Worker. If Concurrency <= 0 it defaults to 4.
func New(cfg Config) *Worker {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 4
	}
	return &Worker{
		cfg: cfg,
		ch:  make(chan string, 1000),
	}
}

// Start spawns worker goroutines and performs startup recovery.
// It blocks until ctx is cancelled.
func (w *Worker) Start(ctx context.Context) {
	log := w.cfg.Logger

	// Startup recovery: re-enqueue any jobs still in "accepted" state.
	farFuture := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	activeIDs, err := w.cfg.Store.ActiveExpired(ctx, farFuture)
	if err != nil {
		log.Error("jobworker: startup recovery failed", slog.String("error", err.Error()))
	} else {
		for _, jobID := range activeIDs {
			status, err := w.cfg.Store.GetStatus(ctx, jobID)
			if err != nil {
				log.Warn("jobworker: recovery get status failed",
					slog.String("job_id", jobID),
					slog.String("error", err.Error()),
				)
				continue
			}
			if status == jobs.StatusAccepted {
				log.Info("jobworker: re-enqueuing recovered job", slog.String("job_id", jobID))
				w.Enqueue(jobID)
			}
		}
	}

	// Spawn worker goroutines.
	var wg sync.WaitGroup
	for i := 0; i < w.cfg.Concurrency; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			log.Info("jobworker: goroutine started", slog.Int("worker_id", id))
			for {
				select {
				case <-ctx.Done():
					return
				case jobID := <-w.ch:
					w.execute(ctx, jobID)
				}
			}
		}(i)
	}

	<-ctx.Done()
	wg.Wait()
}

// Enqueue sends a job ID to the worker channel. Non-blocking: drops and
// logs a warning if the buffer is full.
func (w *Worker) Enqueue(jobID string) {
	select {
	case w.ch <- jobID:
	default:
		w.cfg.Logger.Warn("jobworker: channel full, dropping job",
			slog.String("job_id", jobID),
		)
	}
}

// StoreFiles stores file data for later retrieval during job execution.
func (w *Worker) StoreFiles(jobID string, files map[string][]byte) {
	w.files.Store(jobID, files)
}

// CancelJob looks up a running job's cancel function and calls it.
func (w *Worker) CancelJob(jobID string) {
	if v, ok := w.cancels.Load(jobID); ok {
		if cancel, ok := v.(context.CancelFunc); ok {
			cancel()
		}
	}
}

// execute is the core job lifecycle, called by worker goroutines.
func (w *Worker) execute(ctx context.Context, jobID string) {
	log := w.cfg.Logger

	// Create a per-job cancellable context.
	jobCtx, jobCancel := context.WithCancel(ctx)
	defer jobCancel()
	w.cancels.Store(jobID, jobCancel)
	defer w.cancels.Delete(jobID)

	// --- Step 1: Load job ---
	job, err := w.cfg.Store.Get(jobCtx, jobID)
	if err != nil {
		log.Warn("jobworker: job not found", slog.String("job_id", jobID), slog.String("error", err.Error()))
		return
	}
	if job.Status != jobs.StatusAccepted {
		log.Warn("jobworker: job not in accepted state",
			slog.String("job_id", jobID),
			slog.String("status", string(job.Status)),
		)
		return
	}

	wfName := job.Workflow

	// Track active jobs metric.
	metrics.JobsActive.WithLabelValues(wfName).Inc()
	startTime := time.Now()
	var outcome string
	defer func() {
		metrics.JobsActive.WithLabelValues(wfName).Dec()
		if outcome != "" {
			duration := time.Since(startTime).Seconds()
			metrics.JobsTotal.WithLabelValues(wfName, outcome).Inc()
			metrics.JobDurationSeconds.WithLabelValues(wfName, outcome).Observe(duration)
		}
	}()

	// --- Step 2: Resolve pod ---
	if jobCtx.Err() != nil {
		return
	}

	var comfyClient *comfyui.Client
	var podIP, poolName string

	comfyClient, err = w.cfg.Router.ClientForWorkflow(jobCtx, wfName)
	if err != nil {
		w.failJob(jobCtx, job, "routing_error", "resolve_pod", err.Error(), true)
		outcome = "failed"
		return
	}
	// Store only the bare host (IP or DNS name) so downstream consumers
	// that wrap it with "http://%s:8188" don't double-wrap the scheme.
	podIP = hostFromPoolURL(comfyClient.PoolURL())
	poolName = w.cfg.Router.PoolForWorkflow(wfName)

	// --- Step 3: Transition to uploading ---
	if jobCtx.Err() != nil {
		return
	}

	now := time.Now().UTC()
	updates := map[string]string{
		"pod_ip":     podIP,
		"pool_name":  poolName,
		"started_at": now.Format(time.RFC3339),
	}
	if err := w.cfg.Store.Transition(jobCtx, jobID, jobs.StatusAccepted, jobs.StatusUploading, updates); err != nil {
		w.failJob(jobCtx, job, "state_error", "transition_uploading", err.Error(), true)
		outcome = "failed"
		return
	}
	job.Status = jobs.StatusUploading
	job.PodIP = podIP
	job.PoolName = poolName
	job.StartedAt = &now

	w.emitEvent(jobCtx, job, jobs.EventJobUploading, nil)
	w.emitEvent(jobCtx, job, jobs.EventJobPodAssigned, map[string]any{
		"pod_ip":    podIP,
		"pool_name": poolName,
	})

	// --- Step 4: Upload files + capture to S3 ---
	if jobCtx.Err() != nil {
		return
	}

	prefix := jobS3Prefix(jobID, job.CreatedAt)
	fileMap := make(map[string]string) // client filename -> comfyui stored filename
	var inputArtifacts []jobs.InputArtifact

	if v, ok := w.files.Load(jobID); ok {
		fileData := v.(map[string][]byte)
		for clientFilename, data := range fileData {
			if jobCtx.Err() != nil {
				return
			}

			// Upload to ComfyUI pod.
			storedFilename, err := comfyClient.UploadImage(jobCtx, clientFilename, bytes.NewReader(data))
			if err != nil {
				w.failJob(jobCtx, job, "upload_error", "upload_to_pod", fmt.Sprintf("file %s: %s", clientFilename, err.Error()), true)
				outcome = "failed"
				return
			}
			fileMap[clientFilename] = storedFilename

			// Upload to S3 for archival.
			s3Key := prefix + "inputs/" + storedFilename
			contentType := http.DetectContentType(data)
			contentLength := int64(len(data))
			_, err = w.cfg.S3Client.PutObject(jobCtx, &s3.PutObjectInput{
				Bucket:        &w.cfg.Bucket,
				Key:           &s3Key,
				Body:          bytes.NewReader(data),
				ContentType:   &contentType,
				ContentLength: &contentLength,
			})
			if err != nil {
				metrics.S3OperationsTotal.WithLabelValues("put", "error").Inc()
				w.failJob(jobCtx, job, "s3_error", "upload_input_to_s3", fmt.Sprintf("file %s: %s", clientFilename, err.Error()), true)
				outcome = "failed"
				return
			}
			metrics.S3OperationsTotal.WithLabelValues("put", "ok").Inc()

			inputArtifacts = append(inputArtifacts, jobs.InputArtifact{
				ClientFilename: clientFilename,
				StoredFilename: storedFilename,
				S3URI:          fmt.Sprintf("s3://%s/%s", w.cfg.Bucket, s3Key),
				Bytes:          contentLength,
				ContentType:    contentType,
			})
		}
		// Clean up stored files.
		w.files.Delete(jobID)
	}

	// Persist input artifacts.
	if len(inputArtifacts) > 0 {
		artifactsJSON, err := json.Marshal(inputArtifacts)
		if err != nil {
			w.failJob(jobCtx, job, "internal_error", "marshal_input_artifacts", err.Error(), false)
			outcome = "failed"
			return
		}
		job.InputArtifacts = inputArtifacts
		// Store in Redis as a field update via a no-op transition is not ideal;
		// use the store's Transition for the next real state change. For now
		// we append the event and the artifacts will be captured on completion.
		_ = artifactsJSON // stored via the job struct for later
	}

	w.emitEvent(jobCtx, job, jobs.EventJobInputsCaptured, map[string]any{
		"input_artifacts": inputArtifacts,
	})

	// --- Step 5: Substitute placeholders ---
	if jobCtx.Err() != nil {
		return
	}

	inputsJSON := job.InputsJSON
	if len(fileMap) > 0 {
		inputsJSON, err = SubstitutePlaceholders(inputsJSON, fileMap)
		if err != nil {
			w.failJob(jobCtx, job, "input_error", "substitute_placeholders", err.Error(), false)
			outcome = "failed"
			return
		}
	}

	// --- Step 6: Ensure random seed ---
	if jobCtx.Err() != nil {
		return
	}

	var overrides map[string]map[string]any
	if len(inputsJSON) > 0 {
		if err := json.Unmarshal(inputsJSON, &overrides); err != nil {
			w.failJob(jobCtx, job, "input_error", "unmarshal_inputs", err.Error(), false)
			outcome = "failed"
			return
		}
	}
	if overrides == nil {
		overrides = make(map[string]map[string]any)
	}

	metadataMap := w.cfg.Metadata()
	meta := metadataMap[wfName]
	workflow.EnsureRandomSeed(meta, overrides)

	if seed, ok := workflow.SeedValue(meta, overrides); ok {
		job.EffectiveSeed = &seed
	}

	// Re-marshal overrides back to JSON for storage and merging.
	inputsJSON, err = json.Marshal(overrides)
	if err != nil {
		w.failJob(jobCtx, job, "internal_error", "marshal_inputs", err.Error(), false)
		outcome = "failed"
		return
	}
	job.InputsJSON = inputsJSON

	// --- Step 7: Merge inputs ---
	if jobCtx.Err() != nil {
		return
	}

	workflows := w.cfg.Workflows()
	baseWorkflow, ok := workflows[wfName]
	if !ok {
		w.failJob(jobCtx, job, "config_error", "lookup_workflow", fmt.Sprintf("workflow %q not found", wfName), false)
		outcome = "failed"
		return
	}

	merged, err := workflow.MergeInputs(baseWorkflow, overrides)
	if err != nil {
		w.failJob(jobCtx, job, "merge_error", "merge_inputs", err.Error(), false)
		outcome = "failed"
		return
	}

	// --- Step 8: Queue prompt ---
	if jobCtx.Err() != nil {
		return
	}

	promptID, err := comfyClient.QueuePrompt(jobCtx, merged)
	if err != nil {
		w.failJob(jobCtx, job, "comfyui_error", "queue_prompt", err.Error(), true)
		outcome = "failed"
		return
	}
	job.ComfyUIPromptID = promptID

	w.emitEvent(jobCtx, job, jobs.EventJobSubmitted, map[string]any{
		"comfyui_prompt_id": promptID,
		"inputs":            json.RawMessage(inputsJSON),
	})

	// Build updates for the queued transition: prompt_id, seed, inputs.
	queuedUpdates := map[string]string{
		"comfyui_prompt_id": promptID,
		"inputs":            string(inputsJSON),
	}
	if job.EffectiveSeed != nil {
		queuedUpdates["effective_seed"] = strconv.FormatInt(*job.EffectiveSeed, 10)
	}
	if len(inputArtifacts) > 0 {
		b, _ := json.Marshal(inputArtifacts)
		queuedUpdates["inputs_captured"] = string(b)
	}

	if err := w.cfg.Store.Transition(jobCtx, jobID, jobs.StatusUploading, jobs.StatusQueued, queuedUpdates); err != nil {
		w.failJob(jobCtx, job, "state_error", "transition_queued", err.Error(), true)
		outcome = "failed"
		return
	}
	job.Status = jobs.StatusQueued

	w.emitEvent(jobCtx, job, jobs.EventJobQueued, nil)

	// --- Step 9: Poll loop ---
	transitionedToRunning := false
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	var historyRaw json.RawMessage

	for {
		select {
		case <-jobCtx.Done():
			return
		case <-ticker.C:
		}

		// Check deadline.
		if !job.DeadlineAt.IsZero() && time.Now().After(job.DeadlineAt) {
			log.Warn("jobworker: job deadline exceeded",
				slog.String("job_id", jobID),
				slog.String("prompt_id", promptID),
			)
			// The reaper also handles this, but we can short-circuit.
			return
		}

		historyRaw, err = comfyClient.GetHistory(jobCtx, promptID)
		if err != nil {
			log.Warn("jobworker: poll history failed",
				slog.String("job_id", jobID),
				slog.String("prompt_id", promptID),
				slog.String("error", err.Error()),
			)
			continue
		}

		// Parse the history response.
		status, outputs, historyErr := parseHistory(promptID, historyRaw)
		if historyErr != nil {
			log.Warn("jobworker: parse history failed",
				slog.String("job_id", jobID),
				slog.String("error", historyErr.Error()),
			)
			continue
		}

		switch status {
		case historyStatusEmpty:
			// Not yet in history; still queued.
			continue
		case historyStatusRunning:
			if !transitionedToRunning {
				if err := w.cfg.Store.Transition(jobCtx, jobID, jobs.StatusQueued, jobs.StatusRunning, nil); err != nil {
					log.Warn("jobworker: transition to running failed",
						slog.String("job_id", jobID),
						slog.String("error", err.Error()),
					)
				} else {
					job.Status = jobs.StatusRunning
					transitionedToRunning = true
					w.emitEvent(jobCtx, job, jobs.EventJobRunning, nil)
				}
			}
			continue
		case historyStatusError:
			w.failJob(jobCtx, job, "comfyui_error", "execution", "ComfyUI reported an error", true)
			outcome = "failed"
			return
		case historyStatusCompleted:
			// Store the raw outputs for capture step.
			_ = outputs
			goto captureOutputs
		}
	}

captureOutputs:

	// --- Step 10: Capture outputs ---
	if jobCtx.Err() != nil {
		return
	}

	job.RawComfyUIHistory = historyRaw

	// Re-parse to get outputs map.
	_, outputsMap, _ := parseHistoryOutputs(promptID, historyRaw)

	var outputArtifacts []jobs.OutputArtifact
	outputIndex := 0

	// Sort node IDs for deterministic ordering.
	nodeIDs := make([]string, 0, len(outputsMap))
	for nodeID := range outputsMap {
		nodeIDs = append(nodeIDs, nodeID)
	}
	sort.Strings(nodeIDs)

	for _, nodeID := range nodeIDs {
		nodeOutput := outputsMap[nodeID]
		kind := deriveOutputKind(nodeOutput)

		images, _ := nodeOutput["images"].([]any)
		for _, imgAny := range images {
			img, ok := imgAny.(map[string]any)
			if !ok {
				continue
			}
			filename, _ := img["filename"].(string)
			imgType, _ := img["type"].(string)
			if filename == "" || imgType != "output" {
				continue
			}

			if jobCtx.Err() != nil {
				return
			}

			// Fetch from pod.
			body, contentType, err := comfyClient.GetOutput(jobCtx, filename)
			if err != nil {
				log.Error("jobworker: failed to fetch output from pod",
					slog.String("job_id", jobID),
					slog.String("filename", filename),
					slog.String("error", err.Error()),
				)
				metrics.S3OperationsTotal.WithLabelValues("get", "error").Inc()
				continue
			}
			imgData, err := io.ReadAll(body)
			body.Close()
			if err != nil {
				log.Error("jobworker: failed to read output body",
					slog.String("job_id", jobID),
					slog.String("filename", filename),
					slog.String("error", err.Error()),
				)
				continue
			}

			// Upload to S3.
			s3Key := fmt.Sprintf("%soutputs/%d-%s", prefix, outputIndex, filename)
			contentLength := int64(len(imgData))
			_, err = w.cfg.S3Client.PutObject(jobCtx, &s3.PutObjectInput{
				Bucket:        &w.cfg.Bucket,
				Key:           &s3Key,
				Body:          bytes.NewReader(imgData),
				ContentType:   &contentType,
				ContentLength: &contentLength,
			})
			if err != nil {
				log.Error("jobworker: failed to upload output to S3",
					slog.String("job_id", jobID),
					slog.String("key", s3Key),
					slog.String("error", err.Error()),
				)
				metrics.S3OperationsTotal.WithLabelValues("put", "error").Inc()
				continue
			}
			metrics.S3OperationsTotal.WithLabelValues("put", "ok").Inc()

			// Derive format from filename extension.
			format := ""
			for i := len(filename) - 1; i >= 0; i-- {
				if filename[i] == '.' {
					format = filename[i+1:]
					break
				}
			}

			outputArtifacts = append(outputArtifacts, jobs.OutputArtifact{
				Index:    outputIndex,
				NodeID:   nodeID,
				Kind:     kind,
				Format:   format,
				FetchURL: fmt.Sprintf("/v1/jobs/%s/outputs/%d", jobID, outputIndex),
				S3URI:    fmt.Sprintf("s3://%s/%s", w.cfg.Bucket, s3Key),
				Bytes:    contentLength,
			})
			outputIndex++
		}
	}

	// Upload history.json to S3.
	if len(historyRaw) > 0 {
		historyKey := prefix + "history.json"
		historyContentType := "application/json"
		historyLen := int64(len(historyRaw))
		_, err = w.cfg.S3Client.PutObject(jobCtx, &s3.PutObjectInput{
			Bucket:        &w.cfg.Bucket,
			Key:           &historyKey,
			Body:          bytes.NewReader(historyRaw),
			ContentType:   &historyContentType,
			ContentLength: &historyLen,
		})
		if err != nil {
			log.Error("jobworker: failed to upload history.json to S3",
				slog.String("job_id", jobID),
				slog.String("error", err.Error()),
			)
			metrics.S3OperationsTotal.WithLabelValues("put", "error").Inc()
		} else {
			metrics.S3OperationsTotal.WithLabelValues("put", "ok").Inc()
		}
	}

	// Build terminal updates.
	completedAt := time.Now().UTC()
	durationMS := completedAt.Sub(startTime).Milliseconds()
	job.OutputArtifacts = outputArtifacts
	job.CompletedAt = &completedAt
	job.DurationMS = durationMS

	terminalUpdates := map[string]string{
		"completed_at": completedAt.Format(time.RFC3339),
		"duration_ms":  strconv.FormatInt(durationMS, 10),
	}
	if len(outputArtifacts) > 0 {
		b, _ := json.Marshal(outputArtifacts)
		terminalUpdates["outputs"] = string(b)
	}
	if len(historyRaw) > 0 {
		terminalUpdates["raw_comfyui_history"] = string(historyRaw)
	}
	if job.EffectiveSeed != nil {
		terminalUpdates["effective_seed"] = strconv.FormatInt(*job.EffectiveSeed, 10)
	}

	w.emitEvent(jobCtx, job, jobs.EventJobOutputsCaptured, map[string]any{
		"output_artifacts": outputArtifacts,
	})

	fromStatus := job.Status
	if err := w.cfg.Store.Transition(jobCtx, jobID, fromStatus, jobs.StatusCompleted, terminalUpdates); err != nil {
		log.Error("jobworker: transition to completed failed",
			slog.String("job_id", jobID),
			slog.String("error", err.Error()),
		)
		outcome = "failed"
		return
	}
	job.Status = jobs.StatusCompleted
	outcome = "completed"

	// The terminal event (job_completed) is emitted by Store.Transition for terminal states.
	log.Info("jobworker: job completed",
		slog.String("job_id", jobID),
		slog.String("workflow", wfName),
		slog.Int64("duration_ms", durationMS),
		slog.Int("outputs", len(outputArtifacts)),
	)
}

// failJob transitions a job to failed and emits the failure event.
func (w *Worker) failJob(ctx context.Context, job *jobs.Job, kind, stage, message string, retryable bool) {
	log := w.cfg.Logger
	log.Error("jobworker: job failed",
		slog.String("job_id", job.ID),
		slog.String("kind", kind),
		slog.String("stage", stage),
		slog.String("message", message),
	)

	jobErr := &jobs.JobError{
		Kind:      kind,
		Stage:     stage,
		Message:   message,
		Retryable: retryable,
	}
	errJSON, _ := json.Marshal(jobErr)

	updates := map[string]string{
		"error": string(errJSON),
	}

	// Try from current status.
	err := w.cfg.Store.Transition(ctx, job.ID, job.Status, jobs.StatusFailed, updates)
	if err != nil {
		log.Error("jobworker: failJob transition failed",
			slog.String("job_id", job.ID),
			slog.String("from", string(job.Status)),
			slog.String("error", err.Error()),
		)
	}
	// Terminal event is emitted by Store.Transition.
}

// emitEvent is a helper that appends an event to the store's event stream,
// logging any error without failing the job.
func (w *Worker) emitEvent(ctx context.Context, job *jobs.Job, eventType string, data map[string]any) {
	evt := jobs.NewEvent(job, eventType, data)
	if err := w.cfg.Store.AppendEvent(ctx, evt); err != nil {
		w.cfg.Logger.Error("jobworker: failed to emit event",
			slog.String("job_id", job.ID),
			slog.String("event_type", eventType),
			slog.String("error", err.Error()),
		)
	}
}

// jobS3Prefix returns the S3 key prefix for a job's artifacts.
func jobS3Prefix(jobID string, createdAt time.Time) string {
	return fmt.Sprintf("comfyui/jobs/%d/%02d/%02d/%s/",
		createdAt.Year(), createdAt.Month(), createdAt.Day(), jobID)
}

// deriveOutputKind inspects a ComfyUI node output map and returns the
// artifact kind: "image", "gif", "text", or "unknown".
func deriveOutputKind(nodeOutput map[string]any) string {
	if _, ok := nodeOutput["images"]; ok {
		return "image"
	}
	if _, ok := nodeOutput["gifs"]; ok {
		return "gif"
	}
	if _, ok := nodeOutput["text"]; ok {
		return "text"
	}
	return "unknown"
}

// --------------------------------------------------------------------------
// ComfyUI history parsing
// --------------------------------------------------------------------------

type historyStatus int

const (
	historyStatusEmpty     historyStatus = iota // prompt not yet in history
	historyStatusRunning                        // executing
	historyStatusCompleted                      // completed successfully
	historyStatusError                          // ComfyUI reported an error
)

// parseHistory parses the ComfyUI /history/{promptID} response and returns
// the execution status plus the raw outputs JSON (if completed).
func parseHistory(promptID string, raw json.RawMessage) (historyStatus, json.RawMessage, error) {
	// The history response is: { "promptID": { "status": {...}, "outputs": {...} } }
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return historyStatusEmpty, nil, fmt.Errorf("unmarshal history top: %w", err)
	}

	promptRaw, ok := top[promptID]
	if !ok {
		// Prompt not yet in history.
		return historyStatusEmpty, nil, nil
	}

	var entry struct {
		Status struct {
			Completed bool   `json:"completed"`
			StatusStr string `json:"status_str"`
		} `json:"status"`
		Outputs json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(promptRaw, &entry); err != nil {
		return historyStatusEmpty, nil, fmt.Errorf("unmarshal history entry: %w", err)
	}

	if !entry.Status.Completed {
		// Present in history but not completed means it's running.
		return historyStatusRunning, nil, nil
	}

	if entry.Status.StatusStr != "" && entry.Status.StatusStr != "success" {
		return historyStatusError, nil, nil
	}

	return historyStatusCompleted, entry.Outputs, nil
}

// parseHistoryOutputs extracts the per-node output maps from the history response.
func parseHistoryOutputs(promptID string, raw json.RawMessage) (historyStatus, map[string]map[string]any, error) {
	status, outputsRaw, err := parseHistory(promptID, raw)
	if err != nil || status != historyStatusCompleted {
		return status, nil, err
	}

	var outputs map[string]map[string]any
	if err := json.Unmarshal(outputsRaw, &outputs); err != nil {
		return historyStatusCompleted, nil, fmt.Errorf("unmarshal outputs: %w", err)
	}
	return historyStatusCompleted, outputs, nil
}

// hostFromPoolURL extracts the bare host (IP or DNS name, no scheme, no port)
// from a pool URL of the form "http://10.0.3.4:8188" or
// "http://cfy-foo.ns.svc.cluster.local:8188". If the input is not a
// well-formed absolute URL it is returned unchanged so callers still have
// something non-empty to record.
func hostFromPoolURL(poolURL string) string {
	u, err := url.Parse(poolURL)
	if err != nil || u.Host == "" {
		return poolURL
	}
	return u.Hostname()
}
