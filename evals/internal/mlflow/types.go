// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package mlflow is a narrow HTTP client for an MLflow tracking server,
// written against MLflow's REST API with the standard library only (Go
// has no official MLflow SDK).
//
// It covers what the run orchestrator needs: experiments, runs with
// params, metrics and tags, dataset inputs, run search by tag, and
// artifact upload through the tracking server's artifact proxy. Model
// registry and stage transitions are out of scope.
//
// The client sends no authentication; put it on a network where the
// tracking server is reachable, or behind a proxy that adds auth.
// Construct with NewClient and check Available() to degrade gracefully
// when MLflow is not configured.
package mlflow

import "fmt"

// ErrNoTrackingURI is returned when the client has no base URL
// configured. Callers should treat this as "MLflow is unavailable in
// this deployment" and degrade gracefully rather than surfacing it as
// a hard failure.
var ErrNoTrackingURI = fmt.Errorf("mlflow: tracking URI not configured")

// Run is a trimmed view of an MLflow run: the fields useful for
// orchestrator lookups (cell-id cache hits) and run reports.
//
// ArtifactURI is the MLflow-managed artifact root for this run (e.g.
// s3://mlflow-artifacts-bucket/<exp>/<run>/artifacts). Set when the
// run is fetched via GetRun; used by GetArtifactURI and the Tracker's
// direct-S3 artifact write path.
type Run struct {
	RunID         string
	ExperimentID  string
	RunName       string
	Status        RunStatus
	ArtifactURI   string
	StartTimeMs   int64
	EndTimeMs     int64
	Params        map[string]string
	Tags          map[string]string
	LatestMetrics map[string]MetricPoint
}

// MetricPoint is one sample of a metric at a specific step.
type MetricPoint struct {
	Value       float64
	Step        int64
	TimestampMs int64
}

// Experiment is the trimmed view of an MLflow experiment.
type Experiment struct {
	ExperimentID     string
	Name             string
	ArtifactLocation string
	LifecycleStage   string
}

// RunStatus tracks the lifecycle of an MLflow run. MLflow's own enum
// strings, re-declared as a typed const so callers don't pass
// free-form strings.
type RunStatus string

const (
	StatusRunning   RunStatus = "RUNNING"
	StatusScheduled RunStatus = "SCHEDULED"
	StatusFinished  RunStatus = "FINISHED"
	StatusFailed    RunStatus = "FAILED"
	StatusKilled    RunStatus = "KILLED"
)

// MetricEntry is one row for LogBatch. Distinct from MetricPoint so
// the batch call is purely a write struct.
type MetricEntry struct {
	Key         string
	Value       float64
	Step        int64
	TimestampMs int64
}

// ParamEntry is one param for LogBatch or CreateRun.
type ParamEntry struct {
	Key   string
	Value string
}

// TagEntry is one tag for LogBatch, CreateRun, or SetTags.
type TagEntry struct {
	Key   string
	Value string
}

// Dataset describes an eval input that the run consumed. Logged via
// LogInputs; MLflow groups runs against the same (name, digest)
// natively in its UI, which gives "runs against the same
// eval set" for free.
//
// Digest is the content identity: two sets with the same digest are
// definitionally equivalent, so MLflow can group runs across them
// without caring about source or name cosmetics. The orchestrator uses
// sha256(manifest_yaml || sorted(entry_id, entry_digest)...), truncated.
type Dataset struct {
	Name       string
	Digest     string
	SourceType string // "local", "s3", "http", ...
	Source     string // bucket/path or URI
	Schema     string // optional
	Profile    string // optional
}

// DatasetInput pairs a Dataset with tags describing how the run
// used it (training, evaluation, etc.). The MLflow UI surfaces the
// mlflow.data.context tag as the column label.
type DatasetInput struct {
	Dataset Dataset
	Tags    []TagEntry
}
