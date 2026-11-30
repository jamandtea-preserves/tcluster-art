// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mlflow

import (
	"bytes"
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

// NewClient returns a Client pointed at baseURL (e.g.
// "http://localhost:5000"). If baseURL is empty, the returned client is
// non-nil but every method returns ErrNoTrackingURI; callers should
// check Available() and degrade.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 10 * time.Second},
	}
}

// Available reports whether the client was constructed with a usable
// base URL.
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

// runJSON is the raw MLflow JSON shape for a run.
type runJSON struct {
	Info struct {
		RunID        string `json:"run_id"`
		ExperimentID string `json:"experiment_id"`
		RunName      string `json:"run_name"`
		Status       string `json:"status"`
		ArtifactURI  string `json:"artifact_uri"`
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
		Status:        RunStatus(r.Info.Status),
		ArtifactURI:   r.Info.ArtifactURI,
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

// GetMetricHistory returns every sample for metricKey on the given
// run, in the order MLflow reports them (typically ascending by step).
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

// SearchRuns queries MLflow for runs matching filter. If experimentIDs
// is nil, MLflow's API requires at least one; callers typically pass
// the experiment they just created, or use listExperimentIDs to search
// across all.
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

	var result struct {
		Runs []runJSON `json:"runs"`
	}
	if err := c.postJSON(ctx, "/api/2.0/mlflow/runs/search", reqBody, &result); err != nil {
		return nil, err
	}
	runs := make([]Run, 0, len(result.Runs))
	for _, r := range result.Runs {
		runs = append(runs, r.toRun())
	}
	return runs, nil
}

// SearchRunByTag finds the most recent run with tags.<tagKey> = tagValue
// across all experiments. Returns (nil, nil) if none found: the
// absence of a run is not an error. This is the cell-id cache lookup
// the run orchestrator calls before generating each cell.
func (c *Client) SearchRunByTag(ctx context.Context, tagKey, tagValue string) (*Run, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}
	expIDs, err := c.listExperimentIDs(ctx)
	if err != nil {
		return nil, err
	}
	if len(expIDs) == 0 {
		return nil, nil
	}
	filter := fmt.Sprintf("tags.%s = '%s'", tagKey, tagValue)
	runs, err := c.SearchRuns(ctx, expIDs, filter, 1)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, nil
	}
	return &runs[0], nil
}

// GetExperimentByName resolves an experiment name to its ID. Returns
// (nil, nil) if no experiment with that name exists; the orchestrator
// uses this in a get-or-create pattern with CreateExperiment.
func (c *Client) GetExperimentByName(ctx context.Context, name string) (*Experiment, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}
	if name == "" {
		return nil, fmt.Errorf("mlflow: name is required")
	}
	q := url.Values{}
	q.Set("experiment_name", name)
	endpoint := c.baseURL + "/api/2.0/mlflow/experiments/get-by-name?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("mlflow: building request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mlflow: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("mlflow: get-by-name returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result struct {
		Experiment struct {
			ExperimentID     string `json:"experiment_id"`
			Name             string `json:"name"`
			ArtifactLocation string `json:"artifact_location"`
			LifecycleStage   string `json:"lifecycle_stage"`
		} `json:"experiment"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("mlflow: decoding response: %w", err)
	}
	return &Experiment{
		ExperimentID:     result.Experiment.ExperimentID,
		Name:             result.Experiment.Name,
		ArtifactLocation: result.Experiment.ArtifactLocation,
		LifecycleStage:   result.Experiment.LifecycleStage,
	}, nil
}

// listExperimentIDs returns all experiment IDs from the server. Used
// by SearchRunByTag since the search API demands experiment_ids.
func (c *Client) listExperimentIDs(ctx context.Context) ([]string, error) {
	endpoint := c.baseURL + "/api/2.0/mlflow/experiments/search?max_results=200"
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

// GetArtifactURI returns the raw artifact URI for a run, as recorded
// by MLflow. The URI may use the mlflow-artifacts:/ proxy scheme (the
// tracking server proxies artifact I/O through its configured backend)
// or a direct scheme such as s3:// (clients write straight to storage).
// UploadArtifact below expects the proxy scheme, which a tracking
// server started with --serve-artifacts provides.
func (c *Client) GetArtifactURI(ctx context.Context, runID string) (string, error) {
	if !c.Available() {
		return "", ErrNoTrackingURI
	}
	run, err := c.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}
	if run.ArtifactURI == "" {
		return "", fmt.Errorf("mlflow: run %s has no artifact_uri", runID)
	}
	return run.ArtifactURI, nil
}

// UploadArtifact streams a local file to MLflow's artifact proxy,
// placing it at the given relative path within the run's artifact
// tree. Works regardless of whether MLflow's backing store is the local
// filesystem, S3, Azure and so on: the tracking server resolves the
// backend.
//
// This uses the proxy REST endpoint:
//
//	PUT /api/2.0/mlflow-artifacts/artifacts/<artifact-uri-path>/<relPath>
//
// For runs whose artifact URI is mlflow-artifacts:/70/<run>/artifacts,
// an artifact at output.png lands at
// /api/2.0/mlflow-artifacts/artifacts/70/<run>/artifacts/output.png.
//
// The body is buffered in memory, which is fine for image-sized files
// and not meant for model-sized ones.
func (c *Client) UploadArtifact(ctx context.Context, artifactURI, relPath string, body io.Reader, contentType string) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if artifactURI == "" || relPath == "" {
		return fmt.Errorf("mlflow: artifact_uri and relPath are required")
	}
	// Extract the path portion of the artifact URI: everything after
	// the scheme (mlflow-artifacts:/70/<run>/artifacts gives
	// 70/<run>/artifacts).
	_, after, ok := strings.Cut(artifactURI, "://")
	if !ok {
		// mlflow-artifacts:/... form has a single colon, not "://".
		// Handle that case too.
		after = strings.TrimPrefix(artifactURI, "mlflow-artifacts:")
		after = strings.TrimPrefix(after, "/")
	}
	if after == "" {
		return fmt.Errorf("mlflow: could not parse artifact_uri %q", artifactURI)
	}

	endpoint := c.baseURL + "/api/2.0/mlflow-artifacts/artifacts/" + strings.TrimLeft(after, "/") + "/" + strings.TrimLeft(relPath, "/")

	// Pre-read into memory so we can set an explicit Content-Length
	// on the request. Go's net/http only auto-populates
	// ContentLength for a small set of body types (*bytes.Buffer,
	// *bytes.Reader, *strings.Reader); anything else (e.g., *os.File)
	// defaults to chunked transfer-encoding, which MLflow's artifact
	// proxy can silently store as a 0-byte artifact. Image-sized files
	// buffer cheaply.
	data, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("mlflow: read artifact body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("mlflow: build artifact upload: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.ContentLength = int64(len(data))
	// Artifact uploads can exceed the default 10s JSON-read timeout.
	// Bound to 60s to give the proxy room for larger PNGs / YAML
	// bundles while still surfacing true hangs.
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("mlflow: artifact upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("mlflow: artifact upload returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// parseS3URI splits an s3://bucket/key/prefix URI into its two
// components. Duplicated from internal/harvest (unexported there);
// small enough to keep local.
func parseS3URI(uri string) (bucket, key string, err error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", fmt.Errorf("parse s3 uri %q: %w", uri, err)
	}
	if u.Scheme != "s3" {
		return "", "", fmt.Errorf("not an s3:// uri: %q", uri)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("s3 uri %q has no bucket", uri)
	}
	return u.Host, strings.TrimPrefix(u.Path, "/"), nil
}

// getJSON is a thin GET + JSON decode helper used by read methods.
func (c *Client) getJSON(ctx context.Context, endpoint string, out any) error {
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

// postJSON is a thin POST + JSON encode/decode helper used by write
// methods and SearchRuns. Pass nil for out when the body is {}.
func (c *Client) postJSON(ctx context.Context, path string, body any, out any) error {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("mlflow: marshaling request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, strings.NewReader(string(bodyBytes)))
	if err != nil {
		return fmt.Errorf("mlflow: building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("mlflow: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		peek, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("mlflow: %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(peek)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("mlflow: decoding response: %w", err)
	}
	return nil
}
