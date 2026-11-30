// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/mlflow"
)

// Tracker wraps the MLflow client with the dual-write semantics the
// orchestrator expects:
//
//   - If the client is nil or !Available(), every method is a no-op
//     so local-only runs work identically with or without MLflow.
//   - Non-cache-related failures are logged as warnings and never
//     abort the run. The S3/local-disk artifact is authoritative;
//     MLflow is queryable secondary.
//   - Cache lookup returns (hit=false) on any error, so a broken
//     MLflow still lets runs proceed by regenerating.
type Tracker struct {
	client       *mlflow.Client
	experimentID string
	parentRunID  string
	sweepID      string // the MLflow-visible sweep identifier; = run.ID
	logger       *slog.Logger
}

// NewTracker constructs a Tracker. Pass a nil client (or one whose
// Available() is false) for no-op mode.
func NewTracker(client *mlflow.Client, logger *slog.Logger) *Tracker {
	if logger == nil {
		logger = slog.Default()
	}
	return &Tracker{client: client, logger: logger}
}

// Active reports whether MLflow writes will actually happen.
func (t *Tracker) Active() bool {
	return t != nil && t.client != nil && t.client.Available()
}

// StartParent resolves (or creates) the experiment, creates the
// sweep-level parent run, and records its ID on the Run struct. Any
// MLflow error is logged and leaves Tracker in no-op mode.
func (t *Tracker) StartParent(ctx context.Context, run *Run) {
	if !t.Active() || run.MLflowExperiment == "" {
		return
	}
	expID, err := t.client.GetOrCreateExperiment(ctx, run.MLflowExperiment)
	if err != nil {
		t.logger.Warn("mlflow: get-or-create experiment failed, continuing without MLflow",
			"experiment", run.MLflowExperiment, "error", err)
		t.disable()
		return
	}
	t.experimentID = expID
	t.sweepID = run.ID

	// Parent run tags. MLflow's UI reads some special "mlflow.*" tags
	// (mlflow.note.content is the Description field, mlflow.user the
	// author). The harness's own tags sit alongside them for
	// programmatic filtering.
	tags := []mlflow.TagEntry{
		{Key: "run.type", Value: "sweep"},
		{Key: "sweep.id", Value: run.ID},
		{Key: "sweep.name", Value: run.SweepName},
		{Key: "eval_set.id", Value: run.EvalSetID},
		{Key: "eval_set.version", Value: fmt.Sprintf("%d", run.EvalSetVersion)},
		{Key: "harness_sha", Value: run.HarnessSHA},
		{Key: "providers", Value: joinProviderLabels(run.Providers)},
	}
	if note := buildRunDescription(run); note != "" {
		tags = append(tags, mlflow.TagEntry{Key: "mlflow.note.content", Value: note})
	}
	if user := os.Getenv("USER"); user != "" {
		tags = append(tags, mlflow.TagEntry{Key: "mlflow.user", Value: user})
	}

	parentRun, err := t.client.CreateRun(ctx, expID, run.ID, tags)
	if err != nil {
		t.logger.Warn("mlflow: create parent run failed, continuing without MLflow",
			"error", err)
		t.disable()
		return
	}
	t.parentRunID = parentRun.RunID
	run.MLflowParentRun = parentRun.RunID

	// Log provider labels as params so the parent run tells the
	// whole story without diving into per-cell tags.
	params := make([]mlflow.ParamEntry, 0, len(run.Providers))
	for i, p := range run.Providers {
		params = append(params, mlflow.ParamEntry{
			Key:   fmt.Sprintf("provider.%d.label", i),
			Value: p.Label,
		})
		params = append(params, mlflow.ParamEntry{
			Key:   fmt.Sprintf("provider.%d.id", i),
			Value: p.ID,
		})
	}
	if err := t.client.LogBatch(ctx, parentRun.RunID, nil, params, nil); err != nil {
		t.logger.Warn("mlflow: log parent params failed (non-fatal)", "error", err)
	}
}

// LogEvalSetInput records the eval set as an MLflow dataset input on
// the parent run. The digest is
//
//	sha256(manifest_yaml || sorted(entry_id, entry_digest)...)
//
// truncated to 32 hex characters. Two content-identical sets (possibly
// on different machines) produce the same digest, so MLflow groups runs
// over them natively.
//
// Best effort: a failure is logged and does not abort the run.
func (t *Tracker) LogEvalSetInput(ctx context.Context, datasetName string, manifestBytes []byte, entrySHAs []EntrySHAPair, sourceType, source string) {
	if !t.Active() || t.parentRunID == "" {
		return
	}
	digest := computeDatasetDigest(manifestBytes, entrySHAs)
	input := mlflow.DatasetInput{
		Dataset: mlflow.Dataset{
			Name:       datasetName,
			Digest:     digest,
			SourceType: sourceType,
			Source:     source,
		},
		Tags: []mlflow.TagEntry{
			{Key: "mlflow.data.context", Value: "eval"},
		},
	}
	if err := t.client.LogInputs(ctx, t.parentRunID, []mlflow.DatasetInput{input}); err != nil {
		t.logger.Warn("mlflow: log eval-set input failed (non-fatal)",
			"name", datasetName, "error", err)
		return
	}
	t.logger.Debug("mlflow: logged eval-set input",
		"name", datasetName, "digest", digest, "entries", len(entrySHAs))
}

// EntrySHAPair is the (entry_id, sha256) contribution of one entry
// to the dataset digest. Stable across machines; order-independent
// because the digest sorts before hashing.
type EntrySHAPair struct {
	ID     string
	SHA256 string
}

// ComputeDatasetDigestForTest is an exported shim for unit tests that
// pin the digest formula. Not part of the normal API; callers go
// through LogEvalSetInput.
func ComputeDatasetDigestForTest(manifest []byte, entries []EntrySHAPair) string {
	return computeDatasetDigest(manifest, entries)
}

// computeDatasetDigest produces the dataset's content-identity hash.
// Exposed for tests; callers normally go through LogEvalSetInput.
//
// Truncated to 32 hex chars (128 bits of sha256) because MLflow's
// Dataset.digest is capped at 36 characters. 128 bits is plenty of
// collision resistance for eval-set grouping at any realistic scale.
func computeDatasetDigest(manifest []byte, entries []EntrySHAPair) string {
	// Sort a copy so callers don't see their slice mutated and
	// so the hash is deterministic regardless of input order.
	sorted := make([]EntrySHAPair, len(entries))
	copy(sorted, entries)
	sortEntrySHAs(sorted)
	h := sha256.New()
	_, _ = h.Write(manifest)
	for _, p := range sorted {
		_, _ = h.Write([]byte(p.ID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(p.SHA256))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// sortEntrySHAs is a small insertion sort; eval sets hold hundreds of
// entries, not millions.
func sortEntrySHAs(s []EntrySHAPair) {
	for i := 1; i < len(s); i++ {
		j := i
		for j > 0 && s[j-1].ID > s[j].ID {
			s[j-1], s[j] = s[j], s[j-1]
			j--
		}
	}
}

// CacheHit is what LookupCacheHit returns on a usable hit. LatencyMS
// is the original generation's latency (not the cache lookup's);
// callers surface it so reports can show "cached (6.7s)" rather than
// a misleading "cached (0.0s)".
//
// LocalPath is populated whenever the prior MLflow run logged one
// (and the file still exists on this machine). S3URI is populated
// whenever the prior run logged output.s3_uri. Callers try LocalPath
// first for speed; fall back to S3URI when LocalPath is empty or the
// file is gone (for example, a cache hit from another machine).
type CacheHit struct {
	LocalPath string
	S3URI     string
	SHA256    string
	LatencyMS int64
}

// CellOutputPaths carries the absolute locations of a cell's output
// bytes at FinalizeCell time. The Tracker logs both as MLflow params
// so later cache lookups (possibly on a different machine) can serve
// bytes from whichever one is reachable.
type CellOutputPaths struct {
	LocalPath string
	S3URI     string
}

// LookupCacheHit searches prior runs for one tagged cell_id=<hash>
// in status FINISHED. Returns (hit, true) when the hit is usable: the
// old output's local_path exists on disk, or an S3 URI was logged.
func (t *Tracker) LookupCacheHit(ctx context.Context, cellID string) (CacheHit, bool) {
	var hit CacheHit
	if !t.Active() {
		return hit, false
	}
	prior, err := t.client.SearchRunByTag(ctx, "cell_id", cellID)
	if err != nil {
		t.logger.Debug("mlflow: cache lookup failed", "cell_id", cellID[:12], "error", err)
		return hit, false
	}
	if prior == nil {
		return hit, false
	}
	// SearchRunByTag only populates RunID and ExperimentID; fetch the
	// full record for params.
	full, err := t.client.GetRun(ctx, prior.RunID)
	if err != nil {
		t.logger.Debug("mlflow: cache get-run failed", "run_id", prior.RunID, "error", err)
		return hit, false
	}
	if full.Status != mlflow.StatusFinished {
		return hit, false
	}
	hit.LocalPath = full.Params["output.local_path"]
	hit.S3URI = full.Params["output.s3_uri"]
	hit.SHA256 = full.Params["output.sha256"]

	// A usable hit needs at least one reachable location. Local is
	// preferred (fast); S3 is the cross-machine fallback. If local is
	// set but the file is gone, clear it so the caller skips straight
	// to S3 without wasting a syscall.
	if hit.LocalPath != "" {
		if _, err := os.Stat(hit.LocalPath); err != nil {
			hit.LocalPath = ""
		}
	}
	if hit.LocalPath == "" && hit.S3URI == "" {
		return CacheHit{}, false
	}
	// output.latency_ms is a cheap param-backed copy of the
	// latency_ms metric, logged alongside sha/path in FinalizeCell
	// so cache lookups find it in one GetRun call (metric history
	// would be a second round-trip).
	if raw, ok := full.Params["output.latency_ms"]; ok && raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
			hit.LatencyMS = ms
		}
	}
	return hit, true
}

// StartCell creates an MLflow run for one cell, nested under the
// sweep parent. No-op when MLflow is inactive or StartParent did not
// resolve an experiment.
//
// Nesting uses the special mlflow.parentRunId tag, which is how
// MLflow's UI shows the parent/child tree. The plain sweep.id tag
// allows filtering without walking the hierarchy.
func (t *Tracker) StartCell(ctx context.Context, cell *Cell, runName string) {
	if !t.Active() || t.experimentID == "" {
		return
	}
	tags := []mlflow.TagEntry{
		{Key: "mlflow.parentRunId", Value: t.parentRunID},
		{Key: "run.type", Value: "cell"},
		{Key: "sweep.id", Value: t.sweepID},
		{Key: "cell_id", Value: cell.ID},
		{Key: "entry_id", Value: cell.EntryID},
		{Key: "provider", Value: cell.ProviderLabel},
		{Key: "provider.type", Value: cell.ProviderType},
		{Key: "provider.id", Value: cell.ProviderID},
	}
	if cell.Seed != nil {
		tags = append(tags, mlflow.TagEntry{Key: "seed", Value: fmt.Sprintf("%d", *cell.Seed)})
	}
	mlRun, err := t.client.CreateRun(ctx, t.experimentID, runName, tags)
	if err != nil {
		t.logger.Warn("mlflow: create cell run failed (non-fatal)",
			"cell_id", cell.ID[:12], "error", err)
		return
	}
	cell.MLflowRunID = mlRun.RunID
}

// FinalizeCell logs cell metrics + output params + final status. Call
// after the cell's Status is set and output.png is on disk.
//
// paths carries both the absolute local file path and the s3:// URI
// (either can be empty). Both are logged as MLflow params so later
// cache lookups, possibly on another machine, can serve bytes from
// whichever is reachable.
//
// When the cell completed successfully (or was served from cache)
// and a local path is present, the output.png is also uploaded as
// an MLflow artifact on this cell run, so MLflow's run comparison
// view shows outputs side by side: select cell runs, click Compare.
func (t *Tracker) FinalizeCell(ctx context.Context, cell *Cell, paths CellOutputPaths) {
	if !t.Active() || cell.MLflowRunID == "" {
		return
	}

	// Best-effort artifact upload before the status flip. If it fails,
	// the params still record where the bytes live.
	if paths.LocalPath != "" && (cell.Status == CellCompleted || cell.Status == CellCached) {
		t.LogArtifactFile(ctx, cell.MLflowRunID, paths.LocalPath, "output.png")
	}
	// Upload the cell's full meta.yaml as a sibling artifact so a
	// reviewer looking at a single cell run sees the prompt,
	// provider-specific metadata, timings, skip reasons, and error
	// detail inline without having to traverse back to the parent
	// run. WriteCell writes meta.yaml before FinalizeCell runs; its
	// path is derived from the output path.
	if paths.LocalPath != "" {
		// output path: .../cells/<cell-id>/output.png
		// meta.yaml:   .../cells/<cell-id>/meta.yaml
		cellDir := filepath.Dir(paths.LocalPath)
		metaPath := filepath.Join(cellDir, "meta.yaml")
		if _, err := os.Stat(metaPath); err == nil {
			t.LogArtifactFile(ctx, cell.MLflowRunID, metaPath, "meta.yaml")
		}
		// If the runner staged an input.png in the cell dir (only
		// when the entry had an input sketch and the workflow used
		// it), upload it too. Reviewer lands on a cell and sees
		// output + input side-by-side without having to walk back
		// to the parent run's originals/ tree.
		inputPath := filepath.Join(cellDir, "input.png")
		if _, err := os.Stat(inputPath); err == nil {
			t.LogArtifactFile(ctx, cell.MLflowRunID, inputPath, "input.png")
		}
	}

	params := []mlflow.ParamEntry{
		{Key: "output.sha256", Value: cell.OutputSHA256},
		{Key: "output.local_path", Value: paths.LocalPath},
		{Key: "output.s3_uri", Value: paths.S3URI},
		{Key: "output.provider_job_id", Value: cell.ProviderJobID},
		{Key: "output.latency_ms", Value: fmt.Sprintf("%d", cell.LatencyMS)},
	}
	var metrics []mlflow.MetricEntry
	if cell.LatencyMS > 0 {
		metrics = append(metrics, mlflow.MetricEntry{
			Key:   "latency_ms",
			Value: float64(cell.LatencyMS),
		})
	}
	if err := t.client.LogBatch(ctx, cell.MLflowRunID, metrics, params, nil); err != nil {
		t.logger.Warn("mlflow: log cell batch failed (non-fatal)",
			"cell_id", cell.ID[:12], "error", err)
	}

	status := mlflow.StatusFinished
	if cell.Status == CellFailed {
		status = mlflow.StatusFailed
	}
	if err := t.client.UpdateRun(ctx, cell.MLflowRunID, status, time.Now().UnixMilli()); err != nil {
		t.logger.Warn("mlflow: update cell run failed (non-fatal)",
			"cell_id", cell.ID[:12], "error", err)
	}
}

// LogProgress emits per-cell-completion metrics on the parent run
// so MLflow's charts render a live progress curve during a running
// sweep. Called by the runner after each cell, under the same mutex
// that tallies run.Stats. The network call happens on the caller's
// goroutine, so keep this light.
//
// The running completion count is the metric step, which gives:
//   - cells.progress vs step: a progress ramp whose slope is
//     throughput
//   - cell_latency_ms vs step: per-cell latency, with stalls visible
//     as spikes
//
// Failures are logged at debug level so a flaky MLflow does not spam
// the run's output; only a progress sample is lost.
func (t *Tracker) LogProgress(ctx context.Context, completedCount int, cell *Cell) {
	if !t.Active() || t.parentRunID == "" || cell == nil {
		return
	}
	step := int64(completedCount)
	metrics := []mlflow.MetricEntry{
		{Key: "cells.progress", Value: float64(completedCount), Step: step},
	}
	if cell.LatencyMS > 0 {
		metrics = append(metrics, mlflow.MetricEntry{
			Key:   "cell_latency_ms",
			Value: float64(cell.LatencyMS),
			Step:  step,
		})
	}
	if err := t.client.LogBatch(ctx, t.parentRunID, metrics, nil, nil); err != nil {
		t.logger.Debug("mlflow: log progress failed (non-fatal)",
			"step", step, "error", err)
	}
}

// FinalizeParent closes out the sweep parent run. Optionally accepts
// the cells so per-provider metrics (completed count, mean latency)
// can be aggregated; pass nil for only the roll-ups on Run.Stats.
func (t *Tracker) FinalizeParent(ctx context.Context, run *Run, cells []*Cell) {
	if !t.Active() || t.parentRunID == "" {
		return
	}
	metrics := []mlflow.MetricEntry{
		{Key: "cells.total", Value: float64(run.Stats.Cells)},
		{Key: "cells.completed", Value: float64(run.Stats.Completed)},
		{Key: "cells.cached", Value: float64(run.Stats.Cached)},
		{Key: "cells.failed", Value: float64(run.Stats.Failed)},
		{Key: "cells.skipped", Value: float64(run.Stats.Skipped)},
	}
	// Wall-clock duration of the sweep, for trend charts.
	if !run.StartedAt.IsZero() && !run.CompletedAt.IsZero() {
		dur := run.CompletedAt.Sub(run.StartedAt).Milliseconds()
		if dur > 0 {
			metrics = append(metrics, mlflow.MetricEntry{
				Key: "duration_ms", Value: float64(dur),
			})
		}
	}
	// Per-provider breakdown: counts and mean latency, keyed by provider
	// id.
	for _, m := range perProviderMetrics(cells) {
		metrics = append(metrics, m)
	}

	if err := t.client.LogBatch(ctx, t.parentRunID, metrics, nil, nil); err != nil {
		t.logger.Warn("mlflow: log parent metrics failed (non-fatal)", "error", err)
	}
	if err := t.client.UpdateRun(ctx, t.parentRunID, mlflow.StatusFinished, time.Now().UnixMilli()); err != nil {
		t.logger.Warn("mlflow: update parent run failed (non-fatal)", "error", err)
	}
}

// joinProviderLabels collapses the provider list into a single
// comma-separated tag value, e.g. "workflow-a, workflow-b, hosted".
// Gives reviewers a scannable summary in the experiment runs table
// without expanding into a tree.
func joinProviderLabels(specs []ProviderSpec) string {
	labels := make([]string, 0, len(specs))
	for _, p := range specs {
		labels = append(labels, p.Label)
	}
	return strings.Join(labels, ", ")
}

// buildRunDescription renders the Markdown content that MLflow shows
// in the run's Description field. Combines the sweep YAML's
// description (user-authored intent) with a scannable auto-summary
// block (providers, seeds, eval set) so a reviewer landing cold can
// figure out what this sweep was even for.
func buildRunDescription(run *Run) string {
	var b strings.Builder
	if run.SweepDescription != "" {
		b.WriteString(run.SweepDescription)
		b.WriteString("\n\n---\n\n")
	}
	fmt.Fprintf(&b, "**Eval set:** `%s` (v%d)\n\n", run.EvalSetID, run.EvalSetVersion)
	if labels := joinProviderLabels(run.Providers); labels != "" {
		fmt.Fprintf(&b, "**Providers:** %s\n\n", labels)
	}
	if len(run.Seeds) > 0 {
		seeds := make([]string, len(run.Seeds))
		for i, s := range run.Seeds {
			seeds[i] = fmt.Sprintf("%d", s)
		}
		fmt.Fprintf(&b, "**Seeds:** %s\n\n", strings.Join(seeds, ", "))
	}
	if run.HarnessSHA != "" && run.HarnessSHA != "dev" {
		fmt.Fprintf(&b, "**Harness:** `%s`\n", run.HarnessSHA)
	}
	return strings.TrimSpace(b.String())
}

// perProviderMetrics returns one metric per (provider id, stat)
// pair: completed count, cached count, failed count, mean latency.
// Emits nothing when cells is empty (e.g., FinalizeParent called
// without cell data).
func perProviderMetrics(cells []*Cell) []mlflow.MetricEntry {
	if len(cells) == 0 {
		return nil
	}
	type agg struct {
		completed, cached, failed  int
		latencyTotal, latencyCount int64
	}
	byProvider := make(map[string]*agg)
	for _, c := range cells {
		a := byProvider[c.ProviderID]
		if a == nil {
			a = &agg{}
			byProvider[c.ProviderID] = a
		}
		switch c.Status {
		case CellCompleted:
			a.completed++
		case CellCached:
			a.cached++
		case CellFailed:
			a.failed++
		}
		if c.LatencyMS > 0 && (c.Status == CellCompleted || c.Status == CellCached) {
			a.latencyTotal += c.LatencyMS
			a.latencyCount++
		}
	}
	// Sort labels for stable emission order.
	labels := make([]string, 0, len(byProvider))
	for l := range byProvider {
		labels = append(labels, l)
	}
	sortStrings(labels)

	metrics := make([]mlflow.MetricEntry, 0, len(labels)*3)
	for _, l := range labels {
		a := byProvider[l]
		key := func(suffix string) string {
			return fmt.Sprintf("cells.provider.%s.%s", sanitizeMetricKey(l), suffix)
		}
		metrics = append(metrics, mlflow.MetricEntry{Key: key("completed"), Value: float64(a.completed)})
		if a.cached > 0 {
			metrics = append(metrics, mlflow.MetricEntry{Key: key("cached"), Value: float64(a.cached)})
		}
		if a.failed > 0 {
			metrics = append(metrics, mlflow.MetricEntry{Key: key("failed"), Value: float64(a.failed)})
		}
		if a.latencyCount > 0 {
			mean := float64(a.latencyTotal) / float64(a.latencyCount)
			metrics = append(metrics, mlflow.MetricEntry{Key: key("latency_ms.mean"), Value: mean})
		}
	}
	return metrics
}

// sanitizeMetricKey makes a provider label safe to embed in a
// metric key. MLflow allows alphanumerics, underscores, dashes,
// periods, slashes, and spaces in keys; anything else is replaced
// with an underscore.
func sanitizeMetricKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// LogArtifactFile uploads localPath to the MLflow-managed artifact
// storage for the given run, at the relative artifact path
// artifactRelPath.
//
// Uses MLflow's artifact proxy API, so the tracking server resolves
// its storage backend (S3, local filesystem and so on). Files are
// image-sized, so buffering through the proxy is cheap.
//
// No-op when the tracker is inactive. Upload failures are logged as
// warnings and swallowed: MLflow artifacts are best effort, and the
// run store's copies are authoritative.
func (t *Tracker) LogArtifactFile(ctx context.Context, runID, localPath, artifactRelPath string) {
	if !t.Active() {
		return
	}
	if runID == "" || localPath == "" || artifactRelPath == "" {
		t.logger.Warn("mlflow: LogArtifactFile called with empty arg (non-fatal)",
			"run_id", runID, "local_path", localPath, "artifact", artifactRelPath)
		return
	}

	artifactURI, err := t.client.GetArtifactURI(ctx, runID)
	if err != nil {
		t.logger.Warn("mlflow: resolve artifact URI failed (non-fatal)",
			"run_id", runID, "error", err)
		return
	}

	f, err := os.Open(localPath)
	if err != nil {
		t.logger.Warn("mlflow: open local artifact failed (non-fatal)",
			"path", localPath, "error", err)
		return
	}
	defer f.Close()

	if err := t.client.UploadArtifact(ctx, artifactURI, artifactRelPath, f, guessContentType(artifactRelPath)); err != nil {
		t.logger.Warn("mlflow: artifact upload failed (non-fatal)",
			"run_id", runID, "artifact", artifactRelPath, "error", err)
		return
	}
	t.logger.Debug("mlflow: uploaded artifact",
		"run_id", runID, "artifact", artifactRelPath)
}

// guessContentType picks a minimal Content-Type for common artifact
// kinds so MLflow's artifact viewer renders them correctly (notably:
// report.html must be text/html for inline preview, images must be
// image/* for the CompareRunArtifactView grid).
func guessContentType(name string) string {
	switch ext := strings.ToLower(filepath.Ext(name)); ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".json":
		return "application/json"
	case ".yaml", ".yml":
		return "application/x-yaml"
	case ".txt", ".log":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// disable nulls out the client so later calls are no-ops. Used when
// a setup step fails; the orchestrator continues without MLflow.
func (t *Tracker) disable() {
	t.client = nil
}
