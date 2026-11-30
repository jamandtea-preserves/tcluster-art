// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package report renders a run as a side-by-side HTML page (one row per
// entry, one image column per provider) plus a plain-text summary.
package report

import (
	"fmt"
	"html/template"
	"os"
	"strings"
	"time"
)

// ReportInput is the rendering-neutral shape of a report: one row per
// entry, each with N image columns. Verdicts are optional summary cards.
type ReportInput struct {
	// Title is the page heading.
	Title string
	// RunID + SetID + SetVersion identify the run.
	RunID      string
	SetID      string
	SetVersion int
	// Subtitle is an optional one-line hint rendered under the title,
	// e.g. "Providers: workflow-a | workflow-b".
	Subtitle    string
	StartedAt   time.Time
	CompletedAt time.Time
	// Verdicts renders summary cards at the top of the report. Nil means
	// no verdict section.
	Verdicts *VerdictSummary
	// Rows is one row per entry.
	Rows []ReportRow
}

// ReportRow is a single entry's line in the report, with N image columns.
type ReportRow struct {
	EntryID  string
	Workflow string
	Status   string
	// Verdict is the per-row tag and header color ("failed", "skipped",
	// or a caller-defined class). Empty means a neutral header.
	Verdict string
	// Error is an optional error message to render under the row.
	Error string
	// Prompt is the full prompt text for this entry (shared input across all
	// output columns). Shown in the row's expandable details block.
	Prompt string
	// PromptExcerpt is a short (~120 char) summary shown in the <summary> line
	// above the collapsed details. Populated by the caller; empty means render
	// a generic "details" label.
	PromptExcerpt string
	// SkipReason is populated when the row was skipped. Rendered prominently
	// in the header so readers know why the output column(s) are empty.
	SkipReason string
	// InfoFields are row-level key/value pairs shown inside the expandable
	// details block (size, seed, labels).
	InfoFields []KV
	// Columns are the image panels for this row, in display order:
	// input, reference, then one per provider.
	Columns []ReportColumn
}

// ReportColumn is one image panel in a row.
type ReportColumn struct {
	// Caption is the panel's visible label ("Input", "Reference", a
	// provider label).
	Caption string
	// ImageB64 is the base64-encoded image bytes. Empty means the renderer
	// falls back to ImageURL (if set) or "not available".
	ImageB64 string
	// ImageMIME is the data-URL media type for ImageB64. Default
	// image/png.
	ImageMIME string
	// ImageURL is the `src` attribute used when ImageB64 is empty. The "thin"
	// report variant populates this with MLflow artifact-proxy URLs so the
	// report size stays small at the cost of requiring MLflow reachability
	// to render. Takes precedence over ImageB64 when both are set; the thin
	// variant's URLs are the ones that resolve inside MLflow's UI.
	ImageURL string
	// Note is a one-line subtext under the image (latency, "cached",
	// "skipped: reason").
	Note string
	// Details are key/value pairs shown inside a per-column expandable
	// <details> block: job_id, seed, sha256, latency_ms and
	// provider-specific metadata.
	Details []KV
}

// KV is a rendered key/value pair. Label is the display label; Value is the
// pre-formatted string shown to the user (no further formatting is applied).
type KV struct {
	Label string
	Value string
}

// VerdictSummary counts outcomes across a run.
type VerdictSummary struct {
	Match   int
	Changed int
	Failed  int
	Skipped int
}

// WriteMultiTextReport writes a plain-text summary file. Exported
// so packages outside report (e.g., internal/run) can feed their own
// ReportInput through the same template.
func WriteMultiTextReport(path string, r ReportInput) error {
	var b strings.Builder

	fmt.Fprintf(&b, "%s: %s\n", r.Title, r.RunID)
	if r.SetID != "" {
		fmt.Fprintf(&b, "Set:        %s (v%d)\n", r.SetID, r.SetVersion)
	}
	if r.Subtitle != "" {
		fmt.Fprintf(&b, "%s\n", r.Subtitle)
	}
	if !r.StartedAt.IsZero() {
		fmt.Fprintf(&b, "Started:    %s\n", r.StartedAt.Format("2006-01-02 15:04:05 UTC"))
	}
	if !r.CompletedAt.IsZero() {
		fmt.Fprintf(&b, "Completed:  %s\n", r.CompletedAt.Format("2006-01-02 15:04:05 UTC"))
	}
	fmt.Fprintf(&b, "\n")

	if r.Verdicts != nil {
		fmt.Fprintf(&b, "Verdicts:\n")
		fmt.Fprintf(&b, "  match:   %d\n", r.Verdicts.Match)
		fmt.Fprintf(&b, "  changed: %d\n", r.Verdicts.Changed)
		fmt.Fprintf(&b, "  failed:  %d\n", r.Verdicts.Failed)
		fmt.Fprintf(&b, "  skipped: %d\n", r.Verdicts.Skipped)
		fmt.Fprintf(&b, "\n")
	}

	fmt.Fprintf(&b, "Per-entry results:\n")
	fmt.Fprintf(&b, "%-40s %-20s %-28s %s\n", "ENTRY", "WORKFLOW", "CELLS", "NOTES")
	fmt.Fprintf(&b, "%s\n", strings.Repeat("-", 100))

	for _, row := range r.Rows {
		notes := ""
		if row.Error != "" {
			notes = row.Error
		}
		status := row.Status
		if status == "" {
			status = row.Verdict
		}
		fmt.Fprintf(&b, "%-40s %-20s %-28s %s\n", short(row.EntryID), row.Workflow, status, notes)
	}

	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// short truncates an ID for the text report's 40-character column.
// The HTML report shows full IDs.
func short(id string) string {
	if len(id) <= 40 {
		return id
	}
	return id[:37] + "..."
}

// WriteMultiHTMLReport renders the N-column HTML template. Exported
// so packages outside report (e.g., internal/run) can feed their own
// ReportInput through the same template.
func WriteMultiHTMLReport(path string, r ReportInput) error {
	tmpl, err := template.New("multi").Funcs(template.FuncMap{
		"dataURL": func(mime, b64 string) template.URL {
			if mime == "" {
				mime = "image/png"
			}
			// Only image/* types reach here; the bytes are base64.
			return template.URL("data:" + mime + ";base64," + b64)
		},
	}).Parse(htmlTemplateMulti)
	if err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return tmpl.Execute(f, r)
}

// htmlTemplateMulti is the N-column comparison template. It renders:
//   - header metadata (run, set, subtitle)
//   - optional verdict cards (only when Verdicts != nil)
//   - one .entry block per row, with .images containing N .panel elements
//
// The CSS uses flexbox so N columns arrange naturally regardless of count.
var htmlTemplateMulti = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}: {{.RunID}}</title>
<style>
  body { font-family: system-ui, sans-serif; max-width: 1400px; margin: 0 auto; padding: 20px; background: #1a1a2e; color: #eee; }
  h1 { color: #e0e0ff; margin-bottom: 4px; }
  .subtitle { color: #8892b0; font-size: 14px; margin-bottom: 16px; }
  .meta { background: #16213e; padding: 12px 16px; border-radius: 6px; margin-bottom: 20px; font-size: 14px; }
  .meta dt { font-weight: 600; color: #8892b0; display: inline; }
  .meta dd { display: inline; margin: 0 16px 0 4px; }
  .verdicts { display: flex; gap: 16px; margin-bottom: 24px; }
  .verdict-card { padding: 12px 20px; border-radius: 6px; text-align: center; min-width: 80px; }
  .verdict-card .count { font-size: 28px; font-weight: 700; }
  .verdict-card .label { font-size: 12px; text-transform: uppercase; }
  .v-match { background: #1b4332; color: #95d5b2; }
  .v-changed { background: #3d1f00; color: #ffb347; }
  .v-failed { background: #3d0000; color: #ff6b6b; }
  .v-skipped { background: #2d2d2d; color: #888; }
  .entry { border: 1px solid #333; border-radius: 8px; margin-bottom: 16px; overflow: hidden; }
  .entry-header { padding: 10px 16px; display: flex; justify-content: space-between; align-items: center; background: #202033; gap: 12px; flex-wrap: wrap; }
  .entry-header.match { background: #1b4332; }
  .entry-header.changed { background: #3d1f00; }
  .entry-header.failed { background: #3d0000; }
  .entry-header.skipped { background: #2d2d2d; }
  .entry-header .id-workflow { font-size: 13px; min-width: 0; }
  .entry-header .id-workflow strong { font-family: ui-monospace, monospace; font-size: 12px; color: #aaa; }
  .entry-header .skip-reason { color: #ffb347; font-size: 12px; }
  .row-info { background: #16213e; padding: 10px 16px; font-size: 13px; border-bottom: 1px solid #333; }
  .row-info summary { cursor: pointer; color: #cdd6f4; list-style: none; }
  .row-info summary::before { content: "▸ "; color: #8892b0; display: inline-block; transition: transform 0.1s; }
  .row-info[open] summary::before { content: "▾ "; }
  .row-info .prompt { color: #eee; white-space: pre-wrap; margin: 8px 0; padding: 8px 10px; background: #111; border-radius: 4px; font-family: ui-monospace, monospace; font-size: 12px; line-height: 1.4; }
  .row-info dl.kv { margin: 8px 0 0; display: grid; grid-template-columns: max-content 1fr; gap: 2px 12px; font-size: 12px; }
  .row-info dl.kv dt { color: #8892b0; font-weight: 600; }
  .row-info dl.kv dd { margin: 0; font-family: ui-monospace, monospace; color: #ddd; word-break: break-all; }
  .images { display: flex; gap: 8px; padding: 12px; background: #111; }
  .images .panel { flex: 1; text-align: center; min-width: 0; }
  .images .panel img { width: 100%; height: auto; border-radius: 4px; cursor: zoom-in; }
  .images .panel img:hover { outline: 2px solid #4a6fa5; }
  dialog.lightbox { border: none; padding: 0; background: #000; max-width: 95vw; max-height: 95vh; border-radius: 8px; }
  dialog.lightbox::backdrop { background: rgba(0,0,0,0.85); }
  dialog.lightbox img { display: block; max-width: 95vw; max-height: 90vh; cursor: zoom-out; }
  dialog.lightbox .cap { color: #aaa; text-align: center; font-size: 12px; padding: 8px; background: #111; font-family: system-ui, sans-serif; }
  .images .panel .cap { font-size: 12px; color: #aaa; margin-bottom: 4px; font-weight: 600; }
  .images .panel .note { font-size: 11px; color: #888; margin-top: 4px; font-family: ui-monospace, monospace; }
  .images .panel details.col-meta { margin-top: 6px; font-size: 11px; text-align: left; }
  .images .panel details.col-meta summary { cursor: pointer; color: #888; list-style: none; text-align: center; }
  .images .panel details.col-meta summary::before { content: "▸ details"; color: #666; }
  .images .panel details.col-meta[open] summary::before { content: "▾ details"; }
  .images .panel details.col-meta dl.kv { margin: 6px 0 0; display: grid; grid-template-columns: max-content 1fr; gap: 2px 10px; }
  .images .panel details.col-meta dl.kv dt { color: #8892b0; font-weight: 600; }
  .images .panel details.col-meta dl.kv dd { margin: 0; color: #ccc; font-family: ui-monospace, monospace; word-break: break-all; }
  .tag { padding: 2px 8px; border-radius: 3px; font-size: 12px; font-weight: 600; }
  .tag.match { background: #2d6a4f; }
  .tag.changed { background: #e76f00; color: #1a1a2e; }
  .tag.failed { background: #d00; }
  .tag.skipped { background: #555; color: #ddd; }
  .err { padding: 8px 16px; color: #ff6b6b; font-size: 13px; }
</style>
</head>
<body>
<h1>{{.Title}}</h1>
{{if .Subtitle}}<div class="subtitle">{{.Subtitle}}</div>{{end}}

<div class="meta">
  <dl>
    <dt>Run:</dt><dd>{{.RunID}}</dd>
    {{if .SetID}}<dt>Set:</dt><dd>{{.SetID}} v{{.SetVersion}}</dd>{{end}}
  </dl>
</div>

{{with .Verdicts}}
<div class="verdicts">
  <div class="verdict-card v-match"><div class="count">{{.Match}}</div><div class="label">match</div></div>
  <div class="verdict-card v-changed"><div class="count">{{.Changed}}</div><div class="label">changed</div></div>
  <div class="verdict-card v-failed"><div class="count">{{.Failed}}</div><div class="label">failed</div></div>
  <div class="verdict-card v-skipped"><div class="count">{{.Skipped}}</div><div class="label">skipped</div></div>
</div>
{{end}}

{{range .Rows}}
<div class="entry">
  <div class="entry-header {{.Verdict}}">
    <div class="id-workflow">
      <strong>{{.EntryID}}</strong>{{if .Workflow}} | {{.Workflow}}{{end}}
      {{if .SkipReason}}<div class="skip-reason">skipped: {{.SkipReason}}</div>{{end}}
    </div>
    {{if .Verdict}}<span class="tag {{.Verdict}}">{{.Verdict}}</span>{{end}}
  </div>

  {{if or .Prompt .InfoFields}}
  <details class="row-info">
    <summary>{{if .PromptExcerpt}}{{.PromptExcerpt}}{{else}}details{{end}}</summary>
    {{if .Prompt}}<div class="prompt">{{.Prompt}}</div>{{end}}
    {{if .InfoFields}}
    <dl class="kv">
      {{range .InfoFields}}<dt>{{.Label}}</dt><dd>{{.Value}}</dd>{{end}}
    </dl>
    {{end}}
  </details>
  {{end}}

  {{if .Columns}}
  <div class="images">
    {{range .Columns}}
    <div class="panel">
      <div class="cap">{{.Caption}}</div>
      {{if .ImageURL}}<img src="{{.ImageURL}}" alt="{{.Caption}}" data-caption="{{.Caption}}" onclick="openLightbox(this)">{{else if .ImageB64}}<img src="{{dataURL .ImageMIME .ImageB64}}" alt="{{.Caption}}" data-caption="{{.Caption}}" onclick="openLightbox(this)">{{else}}<em>not available</em>{{end}}
      {{if .Note}}<div class="note">{{.Note}}</div>{{end}}
      {{if .Details}}
      <details class="col-meta">
        <summary></summary>
        <dl class="kv">
          {{range .Details}}<dt>{{.Label}}</dt><dd>{{.Value}}</dd>{{end}}
        </dl>
      </details>
      {{end}}
    </div>
    {{end}}
  </div>
  {{end}}
  {{if .Error}}<div class="err">Error: {{.Error}}</div>{{end}}
</div>
{{end}}

<dialog class="lightbox" id="lightbox" onclick="this.close()">
  <img id="lightbox-img" alt="">
  <div class="cap" id="lightbox-cap"></div>
</dialog>
<script>
  function openLightbox(img) {
    var dlg = document.getElementById('lightbox');
    document.getElementById('lightbox-img').src = img.src;
    document.getElementById('lightbox-cap').textContent = img.getAttribute('data-caption') || '';
    dlg.showModal();
  }
</script>
</body>
</html>`
