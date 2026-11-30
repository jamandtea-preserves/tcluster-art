// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mlflow

import (
	"context"
	"fmt"
	"time"
)

// CreateExperiment creates an experiment and returns its ID. Fails if
// an experiment with the same name already exists; callers should
// use GetOrCreateExperiment for the idempotent path.
func (c *Client) CreateExperiment(ctx context.Context, name string, artifactLocation string, tags []TagEntry) (string, error) {
	if !c.Available() {
		return "", ErrNoTrackingURI
	}
	if name == "" {
		return "", fmt.Errorf("mlflow: name is required")
	}
	body := struct {
		Name             string         `json:"name"`
		ArtifactLocation string         `json:"artifact_location,omitempty"`
		Tags             []keyValueJSON `json:"tags,omitempty"`
	}{
		Name:             name,
		ArtifactLocation: artifactLocation,
		Tags:             tagsJSON(tags),
	}
	var resp struct {
		ExperimentID string `json:"experiment_id"`
	}
	if err := c.postJSON(ctx, "/api/2.0/mlflow/experiments/create", body, &resp); err != nil {
		return "", err
	}
	return resp.ExperimentID, nil
}

// GetOrCreateExperiment is the idempotent helper the orchestrator uses
// at run startup. Looks up by name; if not found, creates and returns
// the new ID.
func (c *Client) GetOrCreateExperiment(ctx context.Context, name string) (string, error) {
	if !c.Available() {
		return "", ErrNoTrackingURI
	}
	exp, err := c.GetExperimentByName(ctx, name)
	if err != nil {
		return "", err
	}
	if exp != nil {
		return exp.ExperimentID, nil
	}
	return c.CreateExperiment(ctx, name, "", nil)
}

// CreateRun starts a new run under experimentID and returns the run
// record. runName may be empty (MLflow auto-names); tags are optional.
func (c *Client) CreateRun(ctx context.Context, experimentID, runName string, tags []TagEntry) (*Run, error) {
	if !c.Available() {
		return nil, ErrNoTrackingURI
	}
	if experimentID == "" {
		return nil, fmt.Errorf("mlflow: experiment_id is required")
	}
	body := struct {
		ExperimentID string         `json:"experiment_id"`
		RunName      string         `json:"run_name,omitempty"`
		StartTime    int64          `json:"start_time"`
		Tags         []keyValueJSON `json:"tags,omitempty"`
	}{
		ExperimentID: experimentID,
		RunName:      runName,
		StartTime:    time.Now().UnixMilli(),
		Tags:         tagsJSON(tags),
	}
	var resp struct {
		Run runJSON `json:"run"`
	}
	if err := c.postJSON(ctx, "/api/2.0/mlflow/runs/create", body, &resp); err != nil {
		return nil, err
	}
	r := resp.Run.toRun()
	return &r, nil
}

// UpdateRun updates a run's status and end time. Use StatusFinished on
// success, StatusFailed on error. If endTimeMs is 0, the current time
// is used.
func (c *Client) UpdateRun(ctx context.Context, runID string, status RunStatus, endTimeMs int64) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if runID == "" {
		return fmt.Errorf("mlflow: run_id is required")
	}
	if endTimeMs == 0 {
		endTimeMs = time.Now().UnixMilli()
	}
	body := struct {
		RunID   string `json:"run_id"`
		Status  string `json:"status"`
		EndTime int64  `json:"end_time"`
	}{
		RunID:   runID,
		Status:  string(status),
		EndTime: endTimeMs,
	}
	return c.postJSON(ctx, "/api/2.0/mlflow/runs/update", body, nil)
}

// LogParam writes one immutable param. MLflow rejects re-logging a
// param with a different value (by design: params capture the run
// config). Prefer LogBatch for multiple params.
func (c *Client) LogParam(ctx context.Context, runID, key, value string) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if runID == "" || key == "" {
		return fmt.Errorf("mlflow: run_id and key are required")
	}
	body := struct {
		RunID string `json:"run_id"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}{
		RunID: runID,
		Key:   key,
		Value: value,
	}
	return c.postJSON(ctx, "/api/2.0/mlflow/runs/log-parameter", body, nil)
}

// LogMetric writes one metric sample. timestampMs defaults to now if 0.
func (c *Client) LogMetric(ctx context.Context, runID, key string, value float64, step int64, timestampMs int64) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if runID == "" || key == "" {
		return fmt.Errorf("mlflow: run_id and key are required")
	}
	if timestampMs == 0 {
		timestampMs = time.Now().UnixMilli()
	}
	body := struct {
		RunID     string  `json:"run_id"`
		Key       string  `json:"key"`
		Value     float64 `json:"value"`
		Timestamp int64   `json:"timestamp"`
		Step      int64   `json:"step"`
	}{
		RunID:     runID,
		Key:       key,
		Value:     value,
		Timestamp: timestampMs,
		Step:      step,
	}
	return c.postJSON(ctx, "/api/2.0/mlflow/runs/log-metric", body, nil)
}

// SetTag writes (or overwrites) one tag. Tags, unlike params, are
// mutable across the run lifetime.
func (c *Client) SetTag(ctx context.Context, runID, key, value string) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if runID == "" || key == "" {
		return fmt.Errorf("mlflow: run_id and key are required")
	}
	body := struct {
		RunID string `json:"run_id"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}{
		RunID: runID,
		Key:   key,
		Value: value,
	}
	return c.postJSON(ctx, "/api/2.0/mlflow/runs/set-tag", body, nil)
}

// LogInputs associates one or more datasets with a run. MLflow uses
// the dataset (name, digest) pair for grouping runs against the same
// content-identical eval set, which answers "show me runs comparable
// to this one" without a bespoke tag scheme.
//
// REST: POST /api/2.0/mlflow/runs/log-inputs. Accepts a list of
// datasets with optional tags each.
func (c *Client) LogInputs(ctx context.Context, runID string, inputs []DatasetInput) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if runID == "" {
		return fmt.Errorf("mlflow: run_id is required")
	}
	if len(inputs) == 0 {
		return nil
	}
	ds := make([]datasetInputJSON, 0, len(inputs))
	for _, in := range inputs {
		ds = append(ds, datasetInputJSON{
			Dataset: datasetJSON{
				Name:       in.Dataset.Name,
				Digest:     in.Dataset.Digest,
				SourceType: in.Dataset.SourceType,
				Source:     in.Dataset.Source,
				Schema:     in.Dataset.Schema,
				Profile:    in.Dataset.Profile,
			},
			Tags: tagsJSON(in.Tags),
		})
	}
	body := struct {
		RunID    string             `json:"run_id"`
		Datasets []datasetInputJSON `json:"datasets"`
	}{
		RunID:    runID,
		Datasets: ds,
	}
	return c.postJSON(ctx, "/api/2.0/mlflow/runs/log-inputs", body, nil)
}

type datasetInputJSON struct {
	Dataset datasetJSON    `json:"dataset"`
	Tags    []keyValueJSON `json:"tags,omitempty"`
}

type datasetJSON struct {
	Name       string `json:"name"`
	Digest     string `json:"digest"`
	SourceType string `json:"source_type"`
	Source     string `json:"source"`
	Schema     string `json:"schema,omitempty"`
	Profile    string `json:"profile,omitempty"`
}

// LogBatch atomically writes up to 1000 metrics + 100 params + 100
// tags in one call. MLflow enforces those caps server-side; callers
// should chunk larger payloads. This is the preferred call for cell
// run finalization: one round trip per cell.
func (c *Client) LogBatch(ctx context.Context, runID string, metrics []MetricEntry, params []ParamEntry, tags []TagEntry) error {
	if !c.Available() {
		return ErrNoTrackingURI
	}
	if runID == "" {
		return fmt.Errorf("mlflow: run_id is required")
	}
	if len(metrics) == 0 && len(params) == 0 && len(tags) == 0 {
		return nil
	}
	body := struct {
		RunID   string         `json:"run_id"`
		Metrics []metricJSON   `json:"metrics,omitempty"`
		Params  []keyValueJSON `json:"params,omitempty"`
		Tags    []keyValueJSON `json:"tags,omitempty"`
	}{
		RunID:   runID,
		Metrics: metricsJSON(metrics),
		Params:  paramsJSON(params),
		Tags:    tagsJSON(tags),
	}
	return c.postJSON(ctx, "/api/2.0/mlflow/runs/log-batch", body, nil)
}

// keyValueJSON is the on-wire shape MLflow uses for params, tags, and
// log-batch entries.
type keyValueJSON struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type metricJSON struct {
	Key       string  `json:"key"`
	Value     float64 `json:"value"`
	Timestamp int64   `json:"timestamp"`
	Step      int64   `json:"step"`
}

func tagsJSON(in []TagEntry) []keyValueJSON {
	if len(in) == 0 {
		return nil
	}
	out := make([]keyValueJSON, len(in))
	for i, t := range in {
		out[i] = keyValueJSON{Key: t.Key, Value: t.Value}
	}
	return out
}

func paramsJSON(in []ParamEntry) []keyValueJSON {
	if len(in) == 0 {
		return nil
	}
	out := make([]keyValueJSON, len(in))
	for i, p := range in {
		out[i] = keyValueJSON{Key: p.Key, Value: p.Value}
	}
	return out
}

func metricsJSON(in []MetricEntry) []metricJSON {
	if len(in) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	out := make([]metricJSON, len(in))
	for i, m := range in {
		ts := m.TimestampMs
		if ts == 0 {
			ts = now
		}
		out[i] = metricJSON{
			Key:       m.Key,
			Value:     m.Value,
			Timestamp: ts,
			Step:      m.Step,
		}
	}
	return out
}
