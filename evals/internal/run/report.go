// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/report"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

// GenerateReport renders both fat and thin HTML variants + a text
// summary to the run's local report directory. The fat variant
// (base64-inlined images) is portable and offline-readable. The
// thin variant (MLflow artifact-proxy URLs) is ~100 KB and renders
// instantly in MLflow's UI when artifacts are uploaded to the
// corresponding run artifact paths.
//
// Layout written:
//
//	<runDir>/report/report.html      ← fat
//	<runDir>/report/report_thin.html ← thin
//	<runDir>/report/report.txt       ← shared text summary
//	<runDir>/report/cells_summary.json (log_table format, for MLflow)
//
// Column order: input image (if any), reference output (if any), then
// one column per provider in the order declared in the sweep config.
//
// If mlflowBaseURL is empty, only the fat variant's images resolve
// (thin will show "not available" for each image). The tracker is
// responsible for calling this with a populated base URL when
// MLflow is active.
func GenerateReport(runStore Store, setStore store.SetReader, runID string, mlflowBaseURL string) error {
	run, err := runStore.ReadRun(runID)
	if err != nil {
		return fmt.Errorf("read run: %w", err)
	}
	cells, err := runStore.ListCells(runID)
	if err != nil {
		return fmt.Errorf("list cells: %w", err)
	}
	set, err := setStore.ReadSet(run.EvalSetID)
	if err != nil {
		return fmt.Errorf("read eval set: %w", err)
	}

	rows := buildReportRows(run, cells, set, setStore, runStore, runID, mlflowBaseURL)

	// Fat variant: base64-inlined, portable.
	fatInput := report.ReportInput{
		Title:       "Run Report",
		RunID:       run.ID,
		SetID:       run.EvalSetID,
		SetVersion:  run.EvalSetVersion,
		Subtitle:    formatSubtitle(run),
		StartedAt:   run.StartedAt,
		CompletedAt: run.CompletedAt,
		Rows:        stripImageURLs(rows), // fat has no URLs
	}

	// Thin variant: URLs-only, tiny, depends on MLflow reachability.
	thinInput := report.ReportInput{
		Title:       "Run Report",
		RunID:       run.ID,
		SetID:       run.EvalSetID,
		SetVersion:  run.EvalSetVersion,
		Subtitle:    formatSubtitle(run),
		StartedAt:   run.StartedAt,
		CompletedAt: run.CompletedAt,
		Rows:        stripImageB64(rows), // thin has no base64
	}

	reportDir := filepath.Join(runStore.RunDir(runID), "report")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		return err
	}
	if err := report.WriteMultiTextReport(filepath.Join(reportDir, "report.txt"), fatInput); err != nil {
		return fmt.Errorf("text report: %w", err)
	}
	if err := report.WriteMultiHTMLReport(filepath.Join(reportDir, "report.html"), fatInput); err != nil {
		return fmt.Errorf("fat html report: %w", err)
	}
	// The thin variant only renders when MLflow is reachable; without
	// the base URL every image would be "not available".
	// Skip it entirely in local-only runs so we don't litter the
	// report dir with a broken file.
	if mlflowBaseURL != "" {
		if err := report.WriteMultiHTMLReport(filepath.Join(reportDir, "report_thin.html"), thinInput); err != nil {
			return fmt.Errorf("thin html report: %w", err)
		}
	}
	if err := writeCellsSummaryJSON(filepath.Join(reportDir, "cells_summary.json"), run, cells); err != nil {
		return fmt.Errorf("cells summary: %w", err)
	}
	return nil
}

// FinalizeReports generates the reports (both variants) and uploads
// the MLflow-bound artifacts to the parent run: sweep config, run
// yaml, text + thin html reports, cells summary, and the per-entry
// original/input images that the thin variant references. After
// this, a reviewer landing on the MLflow parent run can preview the
// report inline without any filesystem access.
//
// sweepConfigPath is the path to the YAML that drove this sweep;
// it's copied into the MLflow artifact tree for reproducibility.
// Pass an empty string if the sweep was not loaded from disk.
//
// Failures to upload any MLflow artifact are logged but don't fail
// the call: the local (and S3) copies remain authoritative.
func FinalizeReports(
	ctx context.Context,
	runStore Store,
	setStore store.SetReader,
	tracker *Tracker,
	runID string,
	sweepConfigPath string,
) error {
	mlflowBase := ""
	if tracker.Active() {
		mlflowBase = strings.TrimRight(tracker.client.BaseURL(), "/")
	}
	if err := GenerateReport(runStore, setStore, runID, mlflowBase); err != nil {
		return err
	}
	if !tracker.Active() || tracker.parentRunID == "" {
		return nil // local-only; nothing more to do
	}

	runDir := runStore.RunDir(runID)
	reportDir := filepath.Join(runDir, "report")

	// Upload the run's top-level artifacts to the parent run.
	uploads := []struct {
		local     string
		artifact  string
		mandatory bool // currently advisory; all uploads are best-effort
	}{
		{filepath.Join(runDir, "run.yaml"), "run.yaml", true},
		{filepath.Join(reportDir, "report.txt"), "report.txt", false},
		{filepath.Join(reportDir, "report_thin.html"), "report.html", true}, // the thin variant takes the canonical MLflow slot
		{filepath.Join(reportDir, "cells_summary.json"), "cells_summary.json", false},
	}
	for _, u := range uploads {
		if _, err := os.Stat(u.local); err != nil {
			continue
		}
		tracker.LogArtifactFile(ctx, tracker.parentRunID, u.local, u.artifact)
	}

	// Sweep config for reproducibility.
	if sweepConfigPath != "" {
		if _, err := os.Stat(sweepConfigPath); err == nil {
			tracker.LogArtifactFile(ctx, tracker.parentRunID, sweepConfigPath, "sweep_config.yaml")
		}
	}

	// Per-entry inputs + originals that the thin report's <img src>
	// attributes point at. These live under the parent-run artifact
	// tree so a single MLflow run is self-contained for review.
	if err := uploadEntryMedia(ctx, tracker, setStore, runStore, runID); err != nil {
		tracker.logger.Warn("mlflow: upload entry media failed (non-fatal)", "error", err)
	}

	// Link the parent run to the S3 copy of the full report when runs
	// mirror to S3.
	if s3provider, ok := runStore.(S3URIProvider); ok {
		fatS3URI := s3provider.S3URIForRun(runID) + "/report/report.html"
		if err := tracker.client.SetTag(ctx, tracker.parentRunID, "report.s3_uri", fatS3URI); err != nil {
			tracker.logger.Warn("mlflow: set report.s3_uri tag failed (non-fatal)", "error", err)
		}
	}

	return nil
}

// uploadEntryMedia uploads each entry's reference output and first
// input image to the parent run's MLflow artifact tree under
// references/<entry_id>.png and inputs/<entry_id>.png. The thin report
// points at those paths, so it renders side by side with the cell
// outputs without inlined images.
func uploadEntryMedia(
	ctx context.Context,
	tracker *Tracker,
	setStore store.SetReader,
	runStore Store,
	runID string,
) error {
	run, err := runStore.ReadRun(runID)
	if err != nil {
		return err
	}
	// Only entries this run exercised: the eval set may hold hundreds
	// of entries while the sweep ran a few. De-duplicate, since several
	// providers share an entry.
	cells, err := runStore.ListCells(runID)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(cells))
	for _, c := range cells {
		seen[c.EntryID] = struct{}{}
	}

	mediaDir := filepath.Join(runStore.RunDir(runID), "report", "media")
	origDir := filepath.Join(mediaDir, "references")
	inputDir := filepath.Join(mediaDir, "inputs")
	_ = os.MkdirAll(origDir, 0o755)
	_ = os.MkdirAll(inputDir, 0o755)

	for entryID := range seen {
		if orig, err := setStore.ReadReference(run.EvalSetID, entryID, 0); err == nil && len(orig) > 0 {
			localPath := filepath.Join(origDir, entryID+".png")
			if werr := os.WriteFile(localPath, orig, 0o644); werr == nil {
				tracker.LogArtifactFile(ctx, tracker.parentRunID, localPath, "references/"+entryID+".png")
			}
		}
		if input, err := setStore.ReadInputImage(run.EvalSetID, entryID, 0); err == nil && len(input) > 0 {
			localPath := filepath.Join(inputDir, entryID+".png")
			if werr := os.WriteFile(localPath, input, 0o644); werr == nil {
				tracker.LogArtifactFile(ctx, tracker.parentRunID, localPath, "inputs/"+entryID+".png")
			}
		}
	}
	return nil
}

// buildReportRows assembles ReportRows populated with BOTH ImageB64
// and ImageURL for each image panel. The caller strips one or the
// other before rendering the final fat/thin variants.
func buildReportRows(
	run *Run,
	cells []*Cell,
	set *entry.EvalSet,
	setStore store.SetReader,
	runStore Store,
	runID string,
	mlflowBase string,
) []report.ReportRow {
	byEntry := make(map[string][]*Cell)
	for _, c := range cells {
		byEntry[c.EntryID] = append(byEntry[c.EntryID], c)
	}
	providerOrder := make(map[string]int, len(run.Providers))
	for i, p := range run.Providers {
		providerOrder[p.Label] = i
	}

	rows := make([]report.ReportRow, 0, len(set.Entries))
	for _, se := range set.Entries {
		cellsForEntry, ok := byEntry[se.ID]
		if !ok {
			continue
		}
		sort.SliceStable(cellsForEntry, func(i, j int) bool {
			return providerOrder[cellsForEntry[i].ProviderLabel] < providerOrder[cellsForEntry[j].ProviderLabel]
		})

		var entryRec *entry.Entry
		if e, err := setStore.ReadEntry(run.EvalSetID, se.ID); err == nil {
			entryRec = e
		}

		row := report.ReportRow{
			EntryID:    se.ID,
			Workflow:   entryRec.WorkflowName(),
			InfoFields: entryInfo(entryRec),
		}
		if entryRec != nil {
			// The prompt is shared by every provider cell in the row.
			row.Prompt = entryRec.Prompt
			row.PromptExcerpt = excerpt(entryRec.Prompt, 120)
		}

		// Input image column.
		if entryRec != nil && len(entryRec.InputImages) > 0 {
			col := report.ReportColumn{Caption: "Input"}
			if data, err := setStore.ReadInputImage(run.EvalSetID, se.ID, 0); err == nil {
				col.ImageB64 = base64.StdEncoding.EncodeToString(data)
				col.ImageMIME = mimeOf(entryRec.InputImages[0].ContentType)
				if mlflowBase != "" && run.MLflowParentRun != "" {
					col.ImageURL = artifactProxyURL(mlflowBase, run.MLflowParentRun, "inputs/"+se.ID+".png")
				}
			}
			if len(entryRec.InputImages) > 1 {
				col.Note = fmt.Sprintf("first of %d", len(entryRec.InputImages))
			}
			row.Columns = append(row.Columns, col)
		}

		// Reference column (a captured job's original output, or a
		// hand-picked reference image).
		if entryRec != nil && len(entryRec.ReferenceOutputs) > 0 {
			refCol := report.ReportColumn{Caption: "Reference"}
			if ref, err := setStore.ReadReference(run.EvalSetID, se.ID, 0); err == nil {
				refCol.ImageB64 = base64.StdEncoding.EncodeToString(ref)
				if mlflowBase != "" && run.MLflowParentRun != "" {
					refCol.ImageURL = artifactProxyURL(mlflowBase, run.MLflowParentRun, "references/"+se.ID+".png")
				}
			}
			if entryRec.OriginalDurationMS > 0 {
				refCol.Note = fmt.Sprintf("%.1fs at capture", float64(entryRec.OriginalDurationMS)/1000.0)
			}
			row.Columns = append(row.Columns, refCol)
		}

		// One column per provider cell.
		for _, cell := range cellsForEntry {
			col := report.ReportColumn{
				Caption: cell.ProviderLabel,
				Note:    cellNote(cell),
				Details: cellDetails(cell),
			}
			if cell.Status == CellCompleted || cell.Status == CellCached {
				if img, err := runStore.ReadCellOutput(runID, cell.ID); err == nil {
					col.ImageB64 = base64.StdEncoding.EncodeToString(img)
				}
				if mlflowBase != "" && cell.MLflowRunID != "" {
					col.ImageURL = artifactProxyURL(mlflowBase, cell.MLflowRunID, "output.png")
				}
			}
			row.Columns = append(row.Columns, col)
		}

		row.Verdict = entryVerdict(cellsForEntry)
		row.Status = statusSummary(cellsForEntry)
		if row.Verdict == "failed" || row.Verdict == "skipped" {
			row.Error = firstCellError(cellsForEntry)
		}

		rows = append(rows, row)
	}
	return rows
}

// artifactProxyURL builds the MLflow artifact HTTP URL that resolves
// to a single artifact file, suitable for an <img src> attribute.
//
// MLflow's artifact proxy endpoint: GET /get-artifact?run_id=<id>&path=<rel>
func artifactProxyURL(base, runID, artifactPath string) string {
	return fmt.Sprintf("%s/get-artifact?run_id=%s&path=%s",
		base, url.QueryEscape(runID), url.QueryEscape(artifactPath))
}

// stripImageURLs returns a copy of rows with ImageURL cleared on
// each column. Used for the fat variant so base64 is guaranteed to
// take precedence (the template prefers ImageURL when both set).
func stripImageURLs(rows []report.ReportRow) []report.ReportRow {
	out := make([]report.ReportRow, len(rows))
	for i, r := range rows {
		r2 := r
		r2.Columns = make([]report.ReportColumn, len(r.Columns))
		for j, c := range r.Columns {
			c.ImageURL = ""
			r2.Columns[j] = c
		}
		out[i] = r2
	}
	return out
}

// stripImageB64 returns a copy of rows with ImageB64 cleared on
// each column. Used for the thin variant so the HTML file stays
// small (~100 KB vs 20+ MB).
func stripImageB64(rows []report.ReportRow) []report.ReportRow {
	out := make([]report.ReportRow, len(rows))
	for i, r := range rows {
		r2 := r
		r2.Columns = make([]report.ReportColumn, len(r.Columns))
		for j, c := range r.Columns {
			c.ImageB64 = ""
			r2.Columns[j] = c
		}
		out[i] = r2
	}
	return out
}

// writeCellsSummaryJSON persists the cells-summary table in
// MLflow's log_table JSON shape: { columns: [...], data: [[...], ...] }.
// MLflow's artifact viewer renders this as a filterable table inline
// on the parent run.
func writeCellsSummaryJSON(path string, run *Run, cells []*Cell) error {
	cols := []string{
		"entry_id",
		"provider_id",
		"provider",
		"status",
		"latency_ms",
		"sha256",
		"mlflow_cell_run_id",
	}
	data := make([][]any, 0, len(cells))
	for _, c := range cells {
		data = append(data, []any{
			c.EntryID,
			c.ProviderID,
			c.ProviderLabel,
			string(c.Status),
			c.LatencyMS,
			c.OutputSHA256,
			c.MLflowRunID,
		})
	}
	payload := map[string]any{
		"columns": cols,
		"data":    data,
	}
	buf, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, buf, 0o644)
}

func formatSubtitle(run *Run) string {
	labels := make([]string, len(run.Providers))
	for i, p := range run.Providers {
		labels[i] = p.Label
	}
	return "Providers: " + strings.Join(labels, " | ")
}

// entryInfo renders the entry's generation inputs for the row's
// details panel.
func entryInfo(e *entry.Entry) []report.KV {
	if e == nil {
		return nil
	}
	var kvs []report.KV
	if e.NegativePrompt != "" {
		kvs = append(kvs, report.KV{Label: "negative_prompt", Value: e.NegativePrompt})
	}
	if e.Width > 0 && e.Height > 0 {
		kvs = append(kvs, report.KV{Label: "size", Value: fmt.Sprintf("%dx%d", e.Width, e.Height)})
	}
	if e.Seed != nil {
		kvs = append(kvs, report.KV{Label: "seed", Value: fmt.Sprintf("%d", *e.Seed)})
	}
	if wf := e.WorkflowName(); wf != "" {
		kvs = append(kvs, report.KV{Label: "native workflow", Value: wf})
	}
	if len(e.Labels) > 0 {
		keys := make([]string, 0, len(e.Labels))
		for k := range e.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + "=" + e.Labels[k]
		}
		kvs = append(kvs, report.KV{Label: "labels", Value: strings.Join(parts, ", ")})
	}
	return kvs
}

// mimeOf returns an image MIME type for a data: URL, defaulting to PNG.
func mimeOf(contentType string) string {
	if strings.HasPrefix(contentType, "image/") {
		return contentType
	}
	return "image/png"
}

func cellNote(c *Cell) string {
	switch c.Status {
	case CellFailed:
		return "err: " + truncate(c.Error, 60)
	case CellSkipped:
		return "skipped: " + truncate(c.SkipReason, 60)
	case CellCached:
		return "cached (" + formatLatency(c.LatencyMS) + ")"
	case CellCompleted:
		return formatLatency(c.LatencyMS)
	}
	return string(c.Status)
}

// formatLatency renders a latency as "850 ms" or "6.7s".
func formatLatency(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%d ms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

func cellDetails(c *Cell) []report.KV {
	var kvs []report.KV
	kvs = append(kvs, report.KV{Label: "provider", Value: c.ProviderID})
	if c.ProviderType != "" {
		kvs = append(kvs, report.KV{Label: "type", Value: c.ProviderType})
	}
	if c.ProviderJobID != "" {
		kvs = append(kvs, report.KV{Label: "job_id", Value: c.ProviderJobID})
	}
	if c.Seed != nil {
		kvs = append(kvs, report.KV{Label: "seed", Value: fmt.Sprintf("%d", *c.Seed)})
	}
	if c.OutputSHA256 != "" {
		kvs = append(kvs, report.KV{Label: "sha256", Value: c.OutputSHA256})
	}
	if c.LatencyMS > 0 {
		kvs = append(kvs, report.KV{Label: "latency_ms", Value: fmt.Sprintf("%d", c.LatencyMS)})
	}
	if w, ok := c.Metadata["width"]; ok {
		kvs = append(kvs, report.KV{Label: "output size", Value: fmt.Sprintf("%vx%v", w, c.Metadata["height"])})
	}
	for _, k := range []string{"workflow", "model", "revised_prompt", "note"} {
		if v, ok := c.Metadata[k]; ok && fmt.Sprint(v) != "" {
			kvs = append(kvs, report.KV{Label: k, Value: fmt.Sprint(v)})
		}
	}
	kvs = append(kvs, report.KV{Label: "cell_id", Value: c.ID[:16]})
	return kvs
}

// entryVerdict collapses a row's cell statuses into one header color
// class. Conservative: any failure → failed; all-skipped → skipped;
// otherwise neutral.
func entryVerdict(cells []*Cell) string {
	allSkipped := true
	for _, c := range cells {
		if c.Status == CellFailed {
			return "failed"
		}
		if c.Status != CellSkipped {
			allSkipped = false
		}
	}
	if allSkipped {
		return "skipped"
	}
	return ""
}

// statusSummary counts a row's cell statuses, e.g. "2 completed, 1 skipped".
func statusSummary(cells []*Cell) string {
	order := []CellStatus{CellCompleted, CellCached, CellSkipped, CellFailed}
	counts := map[CellStatus]int{}
	for _, c := range cells {
		counts[c.Status]++
	}
	var parts []string
	for _, st := range order {
		if n := counts[st]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, st))
		}
	}
	return strings.Join(parts, ", ")
}

func firstCellError(cells []*Cell) string {
	for _, c := range cells {
		if c.Status == CellFailed && c.Error != "" {
			return c.Error
		}
		if c.Status == CellSkipped && c.SkipReason != "" {
			return c.SkipReason
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// excerpt is a prompt-friendly truncate that collapses whitespace
// so the row's <summary> line stays single-line regardless of the
// prompt's formatting. The full prompt still renders in the
// expanded details panel via ReportRow.Prompt.
func excerpt(s string, n int) string {
	if s == "" {
		return ""
	}
	// Collapse runs of whitespace (incl newlines) to single spaces.
	fields := strings.Fields(s)
	s = strings.Join(fields, " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
