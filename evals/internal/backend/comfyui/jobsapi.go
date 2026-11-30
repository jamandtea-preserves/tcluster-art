// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// JobsAPIDispatcher talks to a live dispatcher's /v1/jobs endpoints.
// apiKey is optional: when set it is sent as X-API-Key, for deployments
// that put the dispatcher behind a key-checking gateway.
type JobsAPIDispatcher struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewJobsAPIDispatcher creates a dispatcher client for the real jobs API.
func NewJobsAPIDispatcher(baseURL, apiKey string) *JobsAPIDispatcher {
	return &JobsAPIDispatcher{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (d *JobsAPIDispatcher) Submit(ctx context.Context, req SubmitRequest) (JobRef, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)

	if err := w.WriteField("workflow", req.Workflow); err != nil {
		return JobRef{}, fmt.Errorf("write workflow field: %w", err)
	}

	inputsJSON, err := json.Marshal(req.Inputs)
	if err != nil {
		return JobRef{}, fmt.Errorf("marshal inputs: %w", err)
	}
	if err := w.WriteField("inputs", string(inputsJSON)); err != nil {
		return JobRef{}, fmt.Errorf("write inputs field: %w", err)
	}

	if req.IdempotencyKey != "" {
		if err := w.WriteField("idempotency_key", req.IdempotencyKey); err != nil {
			return JobRef{}, fmt.Errorf("write idempotency_key: %w", err)
		}
	}

	if len(req.Labels) > 0 {
		labelsJSON, err := json.Marshal(req.Labels)
		if err != nil {
			return JobRef{}, fmt.Errorf("marshal labels: %w", err)
		}
		if err := w.WriteField("labels", string(labelsJSON)); err != nil {
			return JobRef{}, fmt.Errorf("write labels field: %w", err)
		}
	}

	if req.DeadlineSeconds > 0 {
		if err := w.WriteField("deadline_seconds", fmt.Sprintf("%d", req.DeadlineSeconds)); err != nil {
			return JobRef{}, fmt.Errorf("write deadline_seconds: %w", err)
		}
	}

	for _, f := range req.Files {
		part, err := w.CreateFormFile("file", f.Filename)
		if err != nil {
			return JobRef{}, fmt.Errorf("create file part %s: %w", f.Filename, err)
		}
		if _, err := part.Write(f.Data); err != nil {
			return JobRef{}, fmt.Errorf("write file %s: %w", f.Filename, err)
		}
	}

	if err := w.Close(); err != nil {
		return JobRef{}, fmt.Errorf("close multipart: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", d.baseURL+"/v1/jobs", &body)
	if err != nil {
		return JobRef{}, err
	}
	httpReq.Header.Set("Content-Type", w.FormDataContentType())
	d.auth(httpReq)

	resp, err := d.client.Do(httpReq)
	if err != nil {
		return JobRef{}, fmt.Errorf("POST /v1/jobs: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		respBody, _ := io.ReadAll(resp.Body)
		return JobRef{}, fmt.Errorf("POST /v1/jobs: %d %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		JobID     string    `json:"job_id"`
		Status    string    `json:"status"`
		Deadline  time.Time `json:"deadline"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return JobRef{}, fmt.Errorf("decode response: %w", err)
	}

	return JobRef{
		ID:       result.JobID,
		Status:   JobStatus(result.Status),
		Deadline: result.Deadline,
	}, nil
}

func (d *JobsAPIDispatcher) Get(ctx context.Context, id string) (*Job, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/v1/jobs/%s", d.baseURL, id), nil)
	if err != nil {
		return nil, err
	}
	d.auth(httpReq)

	resp, err := d.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("GET /v1/jobs/%s: %w", id, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("job not found: %s", id)
	}
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GET /v1/jobs/%s: %d %s", id, resp.StatusCode, string(respBody))
	}

	var raw struct {
		JobID          string                    `json:"job_id"`
		Workflow       string                    `json:"workflow"`
		WorkflowSHA256 string                    `json:"workflow_sha256"`
		Status         string                    `json:"status"`
		Labels         map[string]string         `json:"labels"`
		IdempotencyKey string                    `json:"idempotency_key"`
		EffectiveSeed  *int64                    `json:"effective_seed"`
		Inputs         map[string]map[string]any `json:"inputs"`
		CreatedAt      time.Time                 `json:"created_at"`
		StartedAt      time.Time                 `json:"started_at"`
		CompletedAt    time.Time                 `json:"completed_at"`
		DurationMS     int64                     `json:"duration_ms"`
		Outputs        []struct {
			Index    int    `json:"index"`
			NodeID   string `json:"node_id"`
			Kind     string `json:"kind"`
			Format   string `json:"format"`
			FetchURL string `json:"fetch_url"`
			S3URI    string `json:"s3_uri"`
			Bytes    int64  `json:"bytes"`
		} `json:"outputs"`
		Error *JobError       `json:"error"`
		Raw   json.RawMessage `json:"raw_comfyui_history"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode job: %w", err)
	}

	job := &Job{
		ID:             raw.JobID,
		Workflow:       raw.Workflow,
		Status:         JobStatus(raw.Status),
		Labels:         raw.Labels,
		IdempotencyKey: raw.IdempotencyKey,
		CreatedAt:      raw.CreatedAt,
		StartedAt:      raw.StartedAt,
		CompletedAt:    raw.CompletedAt,
		EffectiveSeed:  raw.EffectiveSeed,
		WorkflowSHA256: raw.WorkflowSHA256,
		Inputs:         raw.Inputs,
		RawHistory:     raw.Raw,
		Error:          raw.Error,
	}

	for _, o := range raw.Outputs {
		job.Outputs = append(job.Outputs, JobOutput{
			Index:  o.Index,
			NodeID: o.NodeID,
			Kind:   o.Kind,
			Format: o.Format,
			S3URI:  o.S3URI,
			Bytes:  o.Bytes,
		})
	}

	return job, nil
}

func (d *JobsAPIDispatcher) Fetch(ctx context.Context, id string, outputIndex int) ([]byte, error) {
	url := fmt.Sprintf("%s/v1/jobs/%s/outputs/%d", d.baseURL, id, outputIndex)
	httpReq, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	d.auth(httpReq)

	resp, err := d.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("GET outputs/%d: %w", outputIndex, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GET outputs/%d: %d %s", outputIndex, resp.StatusCode, string(respBody))
	}

	return io.ReadAll(resp.Body)
}

func (d *JobsAPIDispatcher) Cancel(ctx context.Context, id string) error {
	httpReq, err := http.NewRequestWithContext(ctx, "DELETE", fmt.Sprintf("%s/v1/jobs/%s", d.baseURL, id), nil)
	if err != nil {
		return err
	}
	d.auth(httpReq)

	resp, err := d.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("DELETE /v1/jobs/%s: %w", id, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("DELETE /v1/jobs/%s: %d %s", id, resp.StatusCode, string(respBody))
	}

	return nil
}

func (d *JobsAPIDispatcher) auth(r *http.Request) {
	if d.apiKey != "" {
		r.Header.Set("X-API-Key", d.apiKey)
	}
}
