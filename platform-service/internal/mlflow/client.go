// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package mlflow is a narrow HTTP client for the MLflow tracking server.
//
// It exists so the platform-service can fetch per-step metric histories and
// run metadata for a running or completed LoRA training job, then surface
// them through MCP tools ("how is the training going?", "pull the logs after
// the fact").  We only implement the two endpoints we actually need:
// runs/get and metrics/get-history — no server-side mutations, no auth, no
// artifact plumbing.  MLflow in this cluster is unauthenticated and reached
// at http://mlflow.mlflow.svc:5000 from inside the cluster.
package mlflow

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to an MLflow tracking server over HTTP.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns a Client pointed at baseURL (e.g. "http://mlflow.mlflow.svc:5000").
// If baseURL is empty, the returned client is non-nil but all methods will
// return a sentinel error — callers should check Available() first.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 10 * time.Second},
	}
}

// Available reports whether the client was constructed with a usable base URL.
func (c *Client) Available() bool {
	return c != nil && c.baseURL != ""
}

// BaseURL returns the MLflow tracking URI.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// Run is a trimmed view of an MLflow run — just the fields useful for
// reporting training progress to an agent or dashboard.
type Run struct {
	RunID        string
	ExperimentID string
	RunName      string
	Status       string // RUNNING, FINISHED, FAILED, SCHEDULED, KILLED
	StartTimeMs  int64
	EndTimeMs    int64
	Params       map[string]string
	Tags         map[string]string
	// LatestMetrics holds the single most recent value for each metric key.
	// For history use GetMetricHistory.
	LatestMetrics map[string]MetricPoint
}

// MetricPoint is one sample of a metric at a specific training step.
type MetricPoint struct {
	Value       float64
	Step        int64
	TimestampMs int64
}

// runJSON is the raw MLflow JSON shape for a run. Used by both GetRun and SearchRuns.
type runJSON struct {
	Info struct {
		RunID        string `json:"run_id"`
		ExperimentID string `json:"experiment_id"`
		RunName      string `json:"run_name"`
		Status       string `json:"status"`
		StartTime    int64  `json:"start_time"`
		EndTime      int64  `json:"end_time"`
	} `json:"info"`
	Data struct {
		Metrics []struct {
			Key       string  `json:"key"`
			Value     float64 `json:"value"`
			Timestamp int64   `json:"timestamp"`
			Step      int64   `json:"step"`
		} `json:"metrics"`
		Params []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"params"`
		Tags []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"tags"`
	} `json:"data"`
}

func (r runJSON) toRun() Run {
	run := Run{
		RunID:         r.Info.RunID,
		ExperimentID:  r.Info.ExperimentID,
		RunName:       r.Info.RunName,
		Status:        r.Info.Status,
		StartTimeMs:   r.Info.StartTime,
		EndTimeMs:     r.Info.EndTime,
		Params:        make(map[string]string, len(r.Data.Params)),
		Tags:          make(map[string]string, len(r.Data.Tags)),
		LatestMetrics: make(map[string]MetricPoint, len(r.Data.Metrics)),
	}
	for _, p := range r.Data.Params {
		run.Params[p.Key] = p.Value
	}
	for _, t := range r.Data.Tags {
		run.Tags[t.Key] = t.Value
	}
	for _, m := range r.Data.Metrics {
		run.LatestMetrics[m.Key] = MetricPoint{
			Value:       m.Value,
			Step:        m.Step,
			TimestampMs: m.Timestamp,
		}
	}
	return run
}

// GetRun fetches run info, params, tags, and latest metric values.
func (c *Client) GetRun(ctx context.Context, runID string) (*Run, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}
	if runID == "" {
		return nil, fmt.Errorf("mlflow: run_id is required")
	}

	q := url.Values{}
	q.Set("run_id", runID)
	endpoint := c.baseURL + "/api/2.0/mlflow/runs/get?" + q.Encode()

	var resp struct {
		Run runJSON `json:"run"`
	}
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return nil, err
	}

	run := resp.Run.toRun()
	return &run, nil
}

// GetMetricHistory returns every sample for metricKey on the given run, in
// the order MLflow reports them (typically ascending by step).
func (c *Client) GetMetricHistory(ctx context.Context, runID, metricKey string) ([]MetricPoint, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}
	if runID == "" || metricKey == "" {
		return nil, fmt.Errorf("mlflow: run_id and metric_key are required")
	}

	q := url.Values{}
	q.Set("run_id", runID)
	q.Set("metric_key", metricKey)
	endpoint := c.baseURL + "/api/2.0/mlflow/metrics/get-history?" + q.Encode()

	var resp struct {
		Metrics []struct {
			Value     float64 `json:"value"`
			Timestamp int64   `json:"timestamp"`
			Step      int64   `json:"step"`
		} `json:"metrics"`
	}
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return nil, err
	}

	out := make([]MetricPoint, len(resp.Metrics))
	for i, m := range resp.Metrics {
		out[i] = MetricPoint{
			Value:       m.Value,
			Step:        m.Step,
			TimestampMs: m.Timestamp,
		}
	}
	return out, nil
}

// SearchRunByTag finds a run by a tag key/value pair across all experiments.
// Returns nil (not an error) if no matching run is found.
func (c *Client) SearchRunByTag(ctx context.Context, tagKey, tagValue string) (*Run, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}

	// MLflow requires experiment_ids for runs/search — without them it
	// searches nothing. Fetch all experiment IDs first.
	expIDs, err := c.listExperimentIDs(ctx)
	if err != nil || len(expIDs) == 0 {
		return nil, err
	}

	filter := fmt.Sprintf("tags.%s = '%s'", tagKey, tagValue)
	endpoint := fmt.Sprintf("%s/api/2.0/mlflow/runs/search", c.baseURL)

	reqBody := struct {
		ExperimentIDs []string `json:"experiment_ids"`
		Filter        string   `json:"filter"`
		MaxResults    int      `json:"max_results"`
	}{
		ExperimentIDs: expIDs,
		Filter:        filter,
		MaxResults:    1,
	}
	bodyBytes, _ := json.Marshal(reqBody)
	body := string(bodyBytes)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("mlflow: building search request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mlflow: search request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mlflow: search returned %d", resp.StatusCode)
	}

	var result struct {
		Runs []struct {
			Info struct {
				RunID        string `json:"run_id"`
				ExperimentID string `json:"experiment_id"`
			} `json:"info"`
		} `json:"runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("mlflow: decoding search response: %w", err)
	}

	if len(result.Runs) == 0 {
		return nil, nil
	}

	return &Run{
		RunID:        result.Runs[0].Info.RunID,
		ExperimentID: result.Runs[0].Info.ExperimentID,
	}, nil
}

// ---------- Model Registry types ----------

// RegisteredModel is a named model in the MLflow model registry.
type RegisteredModel struct {
	Name              string
	CreationTimestamp int64
	LatestVersions    []ModelVersion
	Tags              map[string]string
}

// ModelVersion is a specific version of a registered model.
type ModelVersion struct {
	Name              string
	Version           string
	CreationTimestamp int64
	CurrentStage      string // None, Staging, Production, Archived
	RunID             string
	Tags              map[string]string
}

// ArtifactInfo describes a single artifact file or directory.
type ArtifactInfo struct {
	Path     string
	IsDir    bool
	FileSize int64
}

// ---------- Model Registry methods ----------

// SearchRegisteredModels queries the MLflow model registry.
func (c *Client) SearchRegisteredModels(ctx context.Context, filter string) ([]RegisteredModel, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}

	endpoint := fmt.Sprintf("%s/api/2.0/mlflow/registered-models/search?max_results=100", c.baseURL)
	if filter != "" {
		endpoint += "&filter=" + url.QueryEscape(filter)
	}

	var result struct {
		RegisteredModels []struct {
			Name              string `json:"name"`
			CreationTimestamp int64  `json:"creation_timestamp"`
			Tags              []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"tags"`
			LatestVersions []struct {
				Name              string `json:"name"`
				Version           string `json:"version"`
				CreationTimestamp int64  `json:"creation_timestamp"`
				CurrentStage      string `json:"current_stage"`
				RunID             string `json:"run_id"`
				Tags              []struct {
					Key   string `json:"key"`
					Value string `json:"value"`
				} `json:"tags"`
			} `json:"latest_versions"`
		} `json:"registered_models"`
	}

	if err := c.getJSON(ctx, endpoint, &result); err != nil {
		return nil, err
	}

	var models []RegisteredModel
	for _, rm := range result.RegisteredModels {
		tags := make(map[string]string, len(rm.Tags))
		for _, t := range rm.Tags {
			tags[t.Key] = t.Value
		}
		var versions []ModelVersion
		for _, v := range rm.LatestVersions {
			vtags := make(map[string]string, len(v.Tags))
			for _, t := range v.Tags {
				vtags[t.Key] = t.Value
			}
			versions = append(versions, ModelVersion{
				Name:              v.Name,
				Version:           v.Version,
				CreationTimestamp: v.CreationTimestamp,
				CurrentStage:      v.CurrentStage,
				RunID:             v.RunID,
				Tags:              vtags,
			})
		}
		models = append(models, RegisteredModel{
			Name:              rm.Name,
			CreationTimestamp: rm.CreationTimestamp,
			LatestVersions:    versions,
			Tags:              tags,
		})
	}
	return models, nil
}

// SearchRuns queries MLflow for runs matching a filter.
// If experimentIDs is nil, searches all experiments.
func (c *Client) SearchRuns(ctx context.Context, experimentIDs []string, filter string, maxResults int) ([]Run, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}

	if maxResults <= 0 {
		maxResults = 100
	}

	reqBody := struct {
		ExperimentIDs []string `json:"experiment_ids,omitempty"`
		Filter        string   `json:"filter,omitempty"`
		MaxResults    int      `json:"max_results"`
		OrderBy       []string `json:"order_by,omitempty"`
	}{
		ExperimentIDs: experimentIDs,
		Filter:        filter,
		MaxResults:    maxResults,
		OrderBy:       []string{"start_time DESC"},
	}

	bodyBytes, _ := json.Marshal(reqBody)
	endpoint := fmt.Sprintf("%s/api/2.0/mlflow/runs/search", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(bodyBytes)))
	if err != nil {
		return nil, fmt.Errorf("mlflow: building search request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mlflow: search request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("mlflow: search returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result struct {
		Runs []runJSON `json:"runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("mlflow: decoding search response: %w", err)
	}

	var runs []Run
	for _, r := range result.Runs {
		runs = append(runs, r.toRun())
	}
	return runs, nil
}

// ListArtifacts lists artifacts for a run at the given path.
func (c *Client) ListArtifacts(ctx context.Context, runID, path string) ([]ArtifactInfo, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}

	endpoint := fmt.Sprintf("%s/api/2.0/mlflow/artifacts/list?run_id=%s", c.baseURL, url.QueryEscape(runID))
	if path != "" {
		endpoint += "&path=" + url.QueryEscape(path)
	}

	var result struct {
		Files []struct {
			Path     string `json:"path"`
			IsDir    bool   `json:"is_dir"`
			FileSize int64  `json:"file_size"`
		} `json:"files"`
	}

	if err := c.getJSON(ctx, endpoint, &result); err != nil {
		return nil, err
	}

	var artifacts []ArtifactInfo
	for _, f := range result.Files {
		artifacts = append(artifacts, ArtifactInfo{
			Path:     f.Path,
			IsDir:    f.IsDir,
			FileSize: f.FileSize,
		})
	}
	return artifacts, nil
}

// GetArtifactProxyURL returns the MLflow server URL for downloading an artifact.
// The caller must proxy this request since the browser can't reach the cluster-internal MLflow.
func (c *Client) GetArtifactProxyURL(runID, path string) string {
	return fmt.Sprintf("%s/get-artifact?run_id=%s&path=%s", c.baseURL, url.QueryEscape(runID), url.QueryEscape(path))
}

// TransitionModelVersionStage changes the stage of a model version.
func (c *Client) TransitionModelVersionStage(ctx context.Context, name, version, stage string) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}

	reqBody := struct {
		Name                    string `json:"name"`
		Version                 string `json:"version"`
		Stage                   string `json:"stage"`
		ArchiveExistingVersions bool   `json:"archive_existing_versions"`
	}{
		Name:                    name,
		Version:                 version,
		Stage:                   stage,
		ArchiveExistingVersions: stage == "Production",
	}

	bodyBytes, _ := json.Marshal(reqBody)
	endpoint := fmt.Sprintf("%s/api/2.0/mlflow/model-versions/transition-stage", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(bodyBytes)))
	if err != nil {
		return fmt.Errorf("mlflow: building transition request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("mlflow: transition request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("mlflow: transition returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// listExperimentIDs returns all experiment IDs from the MLflow server.
// Used by SearchRunByTag since MLflow requires experiment_ids for runs/search.
func (c *Client) listExperimentIDs(ctx context.Context) ([]string, error) {
	endpoint := fmt.Sprintf("%s/api/2.0/mlflow/experiments/search?max_results=200", c.baseURL)

	var result struct {
		Experiments []struct {
			ExperimentID string `json:"experiment_id"`
		} `json:"experiments"`
	}
	if err := c.getJSON(ctx, endpoint, &result); err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(result.Experiments))
	for _, e := range result.Experiments {
		ids = append(ids, e.ExperimentID)
	}
	return ids, nil
}

// ErrNoTrackingURI is returned when the client has no base URL configured.
// Callers should treat this as "MLflow is unavailable in this deployment"
// and degrade gracefully rather than surfacing it as a hard failure.
var ErrNoTrackingURI = fmt.Errorf("mlflow: tracking URI not configured")

func (c *Client) getJSON(ctx context.Context, endpoint string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("mlflow: building request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("mlflow: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("mlflow: %s returned %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("mlflow: decoding response: %w", err)
	}
	return nil
}
