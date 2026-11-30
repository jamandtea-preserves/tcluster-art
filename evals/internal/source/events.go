// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

// EventSourceName is the "source" value the dispatcher stamps on its
// events. Events from other sources sharing the stream are ignored.
const EventSourceName = "comfyui-dispatcher"

// S3API is the subset of *s3.Client the events source uses.
type S3API interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// EventsConfig configures a DispatcherEvents source.
type EventsConfig struct {
	// Location of the event stream: "s3://bucket/prefix" (NDJSON files
	// under <prefix>/YYYY/MM/DD/), a local directory (searched
	// recursively for *.ndjson), or the dispatcher's Redis stream as
	// "redis[s]://[user:pass@]host:port[/db][?stream=jobs:events]"
	// (password also from REDIS_PASSWORD). There is no default.
	Location string
	// BlobsDir, when set, serves s3:// image URIs found in events from a
	// local mirror laid out as <BlobsDir>/<bucket>/<key> (what
	// "aws s3 sync s3://bucket <BlobsDir>/bucket" produces). Without it,
	// s3:// URIs are fetched with the S3 client.
	BlobsDir string
	// From/To bound event timestamps, half-open [From, To).
	From time.Time
	To   time.Time
	// Workflows filters jobs by workflow name (empty = all).
	Workflows []string
	// SetID names the resulting eval set.
	SetID string
	// Fields maps workflow name to where its prompt, size and seed live
	// in the native inputs. The key "*" applies to workflows without
	// their own entry. Unmapped fields stay empty: the entry can still
	// be replayed natively, but prompt-only providers skip it.
	Fields map[string]FieldMap
}

// DispatcherEvents builds an eval set from the dispatcher's event
// stream: every job with a completed terminal event, captured inputs
// and at least one output becomes an entry.
type DispatcherEvents struct {
	cfg    EventsConfig
	s3     S3API // may be nil when nothing lives in S3
	logger *slog.Logger
}

// NewDispatcherEvents returns the source. s3Client may be nil when
// both the events and the images are local.
func NewDispatcherEvents(cfg EventsConfig, s3Client S3API, logger *slog.Logger) *DispatcherEvents {
	if logger == nil {
		logger = slog.Default()
	}
	return &DispatcherEvents{cfg: cfg, s3: s3Client, logger: logger}
}

// Kind returns "dispatcher-events".
func (d *DispatcherEvents) Kind() string { return "dispatcher-events" }

// NeedsS3 reports whether the configured locations require an S3
// client. Image URIs inside events may still be s3:// when BlobsDir is
// unset; those need a client too.
func (d *DispatcherEvents) NeedsS3() bool {
	return strings.HasPrefix(d.cfg.Location, "s3://") || d.cfg.BlobsDir == ""
}

// eventEnvelope is the common shape of all dispatcher events.
type eventEnvelope struct {
	Source         string            `json:"source"`
	Timestamp      string            `json:"timestamp"`
	EventType      string            `json:"event_type"`
	JobID          string            `json:"job_id"`
	Workflow       string            `json:"workflow"`
	WorkflowSHA256 string            `json:"workflow_sha256"`
	Labels         map[string]string `json:"labels"`
	EffectiveSeed  *int64            `json:"effective_seed"`
	Data           json.RawMessage   `json:"data"`
}

type jobSubmittedData struct {
	Inputs map[string]map[string]any `json:"inputs"`
}

type inputArtifact struct {
	ClientFilename string `json:"client_filename"`
	StoredFilename string `json:"stored_filename"`
	S3URI          string `json:"s3_uri"`
	Bytes          int64  `json:"bytes"`
	ContentType    string `json:"content_type"`
}

type outputArtifact struct {
	Index  int    `json:"index"`
	NodeID string `json:"node_id"`
	Kind   string `json:"kind"`
	Format string `json:"format"`
	S3URI  string `json:"s3_uri"`
	Bytes  int64  `json:"bytes"`
}

// jobEvents collects all events for a single job.
type jobEvents struct {
	jobID           string
	workflow        string
	workflowSHA256  string
	labels          map[string]string
	effectiveSeed   *int64
	submitted       *jobSubmittedData
	inputArtifacts  []inputArtifact
	outputArtifacts []outputArtifact
	submittedAt     time.Time
	completedAt     time.Time
	terminal        string // completed, failed, timeout, cancelled
}

// Load reads the events in the window and assembles the set.
func (d *DispatcherEvents) Load(ctx context.Context) (*store.MemSet, error) {
	if d.cfg.Location == "" {
		return nil, errors.New("dispatcher-events: an events location (s3://bucket/prefix, redis://host:port, or a directory) is required")
	}
	if err := ValidateID("eval set", d.cfg.SetID); err != nil {
		return nil, err
	}
	if d.cfg.To.IsZero() {
		d.cfg.To = time.Now().UTC()
	}
	if !d.cfg.From.Before(d.cfg.To) {
		return nil, fmt.Errorf("dispatcher-events: empty window [%s, %s)", d.cfg.From.Format(time.RFC3339), d.cfg.To.Format(time.RFC3339))
	}

	events, err := d.readEvents(ctx)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	d.logger.Info("events loaded", "total", len(events))

	jobs := groupByJob(events)
	workflowSet := map[string]bool{}
	for _, w := range d.cfg.Workflows {
		workflowSet[w] = true
	}
	var replayable []*jobEvents
	for _, j := range jobs {
		if j.terminal != "completed" || j.submitted == nil || j.submitted.Inputs == nil || len(j.outputArtifacts) == 0 {
			continue
		}
		if len(workflowSet) > 0 && !workflowSet[j.workflow] {
			continue
		}
		replayable = append(replayable, j)
	}
	// Stable order: by completion time, then job ID.
	sort.Slice(replayable, func(a, b int) bool {
		if !replayable[a].completedAt.Equal(replayable[b].completedAt) {
			return replayable[a].completedAt.Before(replayable[b].completedAt)
		}
		return replayable[a].jobID < replayable[b].jobID
	})
	d.logger.Info("replayable jobs", "jobs", len(jobs), "replayable", len(replayable))
	if len(replayable) == 0 {
		return nil, fmt.Errorf("no replayable jobs found in window %s to %s", d.cfg.From.Format(time.RFC3339), d.cfg.To.Format(time.RFC3339))
	}

	var entries []entry.Entry
	references := map[string][]byte{}
	inputs := map[string][]byte{}
	for _, j := range replayable {
		e := d.buildEntry(j)
		if err := ValidateID("entry", e.ID); err != nil {
			d.logger.Warn("skipping job", "job_id", j.jobID, "error", err)
			continue
		}

		out := j.outputArtifacts[0]
		data, err := d.fetchBlob(ctx, out.S3URI)
		if err != nil {
			d.logger.Warn("skipping job: output download failed", "job_id", j.jobID, "uri", out.S3URI, "error", err)
			continue
		}
		e.ReferenceOutputs[0].SHA256 = sha256Hex(data)
		e.ReferenceOutputs[0].SizeBytes = int64(len(data))
		references[store.BlobKey(e.ID, 0)] = data

		for idx := range e.InputImages {
			uri := e.InputImages[idx].URI
			if uri == "" {
				continue
			}
			data, err := d.fetchBlob(ctx, uri)
			if err != nil {
				d.logger.Warn("input image download failed", "job_id", j.jobID, "index", idx, "uri", uri, "error", err)
				continue
			}
			e.InputImages[idx].SHA256 = sha256Hex(data)
			inputs[store.BlobKey(e.ID, idx)] = data
		}
		entries = append(entries, *e)
	}
	if len(entries) == 0 {
		return nil, errors.New("no entries could be built (all downloads failed?)")
	}

	set := &entry.EvalSet{
		ID:        d.cfg.SetID,
		Version:   1,
		CreatedAt: time.Now().UTC().Truncate(time.Second),
		CreatedBy: "imgevals",
		Source: entry.SetSource{
			Kind:           "dispatcher-events",
			URI:            RedactLocation(d.cfg.Location),
			HarvestWindow:  &entry.TimeWindow{From: d.cfg.From, To: d.cfg.To},
			WorkflowFilter: d.cfg.Workflows,
		},
	}
	return store.NewMemSet(set, entries, references, inputs), nil
}

func (d *DispatcherEvents) buildEntry(j *jobEvents) *entry.Entry {
	e := &entry.Entry{
		ID:     j.jobID,
		Labels: j.labels,
		Seed:   j.effectiveSeed,
		Native: &entry.Native{
			Workflow:       j.workflow,
			WorkflowSHA256: j.workflowSHA256,
			Inputs:         j.submitted.Inputs,
		},
		CapturedAt: j.completedAt,
		Source: entry.EntrySource{
			Kind:          "dispatcher-event",
			EventType:     "job_completed",
			URI:           RedactLocation(d.cfg.Location),
			OriginalJobID: j.jobID,
		},
		OriginalSubmittedAt: j.submittedAt,
		OriginalCompletedAt: j.completedAt,
	}
	// The submit event can be missing (the window started mid-job);
	// leave the duration zero then.
	if !j.submittedAt.IsZero() && j.completedAt.After(j.submittedAt) {
		e.OriginalDurationMS = j.completedAt.Sub(j.submittedAt).Milliseconds()
	}

	normalize(e, d.fieldMap(j.workflow))

	out := j.outputArtifacts[0]
	e.ReferenceOutputs = []entry.OutputArtifact{{
		Index:    0,
		Filename: path.Base(out.S3URI),
		URI:      out.S3URI,
	}}
	for _, in := range j.inputArtifacts {
		name := in.ClientFilename
		if name == "" {
			name = path.Base(in.S3URI)
		}
		e.InputImages = append(e.InputImages, entry.InputImage{
			Filename:       name,
			StoredFilename: in.StoredFilename,
			ContentType:    in.ContentType,
			SizeBytes:      in.Bytes,
			URI:            in.S3URI,
		})
	}
	return e
}

func (d *DispatcherEvents) fieldMap(workflow string) FieldMap {
	if fm, ok := d.cfg.Fields[workflow]; ok {
		return fm
	}
	return d.cfg.Fields["*"]
}

// normalize fills the entry's prompt, size and seed from its native
// inputs according to the field map. The event's effective seed wins
// over the mapped seed field.
func normalize(e *entry.Entry, fm FieldMap) {
	inputs := e.Native.Inputs
	if s, ok := lookup(inputs, fm.Prompt).(string); ok {
		e.Prompt = s
	}
	if s, ok := lookup(inputs, fm.NegativePrompt).(string); ok {
		e.NegativePrompt = s
	}
	if n, ok := asInt64(lookup(inputs, fm.Width)); ok {
		e.Width = int(n)
	}
	if n, ok := asInt64(lookup(inputs, fm.Height)); ok {
		e.Height = int(n)
	}
	if e.Seed == nil {
		if n, ok := asInt64(lookup(inputs, fm.Seed)); ok {
			e.Seed = &n
		}
	}
}

func lookup(inputs map[string]map[string]any, ref string) any {
	node, field, ok := splitRef(ref)
	if !ok {
		return nil
	}
	return inputs[node][field]
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}

// readEvents loads every dispatcher event in the window.
func (d *DispatcherEvents) readEvents(ctx context.Context) ([]eventEnvelope, error) {
	if isRedisLocation(d.cfg.Location) {
		events, err := d.readRedisEvents(ctx)
		if err != nil {
			return nil, err
		}
		return d.inWindow(events), nil
	}

	var files []string
	var open func(string) (io.ReadCloser, error)

	if strings.HasPrefix(d.cfg.Location, "s3://") {
		if d.s3 == nil {
			return nil, errNoS3
		}
		bucket, prefix, err := parseS3URI(d.cfg.Location)
		if err != nil {
			return nil, err
		}
		prefix = strings.Trim(prefix, "/")
		for day := d.cfg.From.UTC().Truncate(24 * time.Hour); day.Before(d.cfg.To); day = day.Add(24 * time.Hour) {
			dayPrefix := strings.TrimPrefix(prefix+"/"+day.Format("2006/01/02")+"/", "/")
			keys, err := d.listS3(ctx, bucket, dayPrefix)
			if err != nil {
				return nil, err
			}
			files = append(files, keys...)
		}
		open = func(key string) (io.ReadCloser, error) {
			out, err := d.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			if err != nil {
				return nil, err
			}
			return out.Body, nil
		}
	} else {
		root := d.cfg.Location
		err := filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !de.IsDir() && strings.HasSuffix(p, ".ndjson") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", root, err)
		}
		sort.Strings(files)
		open = func(p string) (io.ReadCloser, error) { return os.Open(p) }
	}

	var all []eventEnvelope
	for _, f := range files {
		rc, err := open(f)
		if err != nil {
			d.logger.Warn("failed to open NDJSON", "file", f, "error", err)
			continue
		}
		events, err := parseNDJSON(rc)
		rc.Close()
		if err != nil {
			d.logger.Warn("failed to read NDJSON", "file", f, "error", err)
			continue
		}
		all = append(all, d.inWindow(events)...)
	}
	return all, nil
}

// inWindow keeps the events whose timestamp falls in [From, To).
func (d *DispatcherEvents) inWindow(events []eventEnvelope) []eventEnvelope {
	var out []eventEnvelope
	for _, e := range events {
		ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
		if err != nil {
			continue
		}
		if !ts.Before(d.cfg.From) && ts.Before(d.cfg.To) {
			out = append(out, e)
		}
	}
	return out
}

func (d *DispatcherEvents) listS3(ctx context.Context, bucket, prefix string) ([]string, error) {
	var keys []string
	var token *string
	for {
		out, err := d.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String(prefix),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, obj := range out.Contents {
			if obj.Key != nil && strings.HasSuffix(*obj.Key, ".ndjson") {
				keys = append(keys, *obj.Key)
			}
		}
		if out.IsTruncated == nil || !*out.IsTruncated {
			break
		}
		token = out.NextContinuationToken
	}
	return keys, nil
}

func parseNDJSON(r io.Reader) ([]eventEnvelope, error) {
	var events []eventEnvelope
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 256*1024), 16*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var e eventEnvelope
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		if e.Source == EventSourceName {
			events = append(events, e)
		}
	}
	return events, scanner.Err()
}

func groupByJob(events []eventEnvelope) map[string]*jobEvents {
	jobs := make(map[string]*jobEvents)
	for _, e := range events {
		if e.JobID == "" {
			continue
		}
		j, ok := jobs[e.JobID]
		if !ok {
			j = &jobEvents{
				jobID:          e.JobID,
				workflow:       e.Workflow,
				workflowSHA256: e.WorkflowSHA256,
				labels:         e.Labels,
				effectiveSeed:  e.EffectiveSeed,
			}
			jobs[e.JobID] = j
		}
		// Later events can carry fields the first one lacked.
		if j.effectiveSeed == nil && e.EffectiveSeed != nil {
			j.effectiveSeed = e.EffectiveSeed
		}
		if j.workflowSHA256 == "" {
			j.workflowSHA256 = e.WorkflowSHA256
		}

		switch e.EventType {
		case "comfyui/job_submitted":
			var data jobSubmittedData
			if err := json.Unmarshal(e.Data, &data); err == nil {
				j.submitted = &data
			}
			if ts, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
				j.submittedAt = ts
			}
		case "comfyui/job_inputs_captured":
			var data struct {
				InputArtifacts []inputArtifact `json:"input_artifacts"`
			}
			if err := json.Unmarshal(e.Data, &data); err == nil {
				j.inputArtifacts = data.InputArtifacts
			}
		case "comfyui/job_outputs_captured":
			var data struct {
				OutputArtifacts []outputArtifact `json:"output_artifacts"`
			}
			if err := json.Unmarshal(e.Data, &data); err == nil {
				j.outputArtifacts = data.OutputArtifacts
			}
		case "comfyui/job_completed":
			j.terminal = "completed"
			if ts, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
				j.completedAt = ts
			}
		case "comfyui/job_failed":
			j.terminal = "failed"
		case "comfyui/job_timeout":
			j.terminal = "timeout"
		case "comfyui/job_cancelled":
			j.terminal = "cancelled"
		}
	}
	return jobs
}

// fetchBlob reads an image referenced from an event: an s3:// URI
// (from BlobsDir when set, else via S3), a file:// URI, or a path
// (relative paths resolve against a local events directory, and
// against the working directory for S3 and Redis locations).
func (d *DispatcherEvents) fetchBlob(ctx context.Context, uri string) ([]byte, error) {
	switch {
	case uri == "":
		return nil, errors.New("empty uri")
	case strings.HasPrefix(uri, "s3://"):
		bucket, key, err := parseS3URI(uri)
		if err != nil {
			return nil, err
		}
		if d.cfg.BlobsDir != "" {
			return os.ReadFile(filepath.Join(d.cfg.BlobsDir, bucket, filepath.FromSlash(key)))
		}
		if d.s3 == nil {
			return nil, errNoS3
		}
		out, err := d.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			return nil, fmt.Errorf("get %s: %w", uri, err)
		}
		defer out.Body.Close()
		return io.ReadAll(out.Body)
	case strings.HasPrefix(uri, "file://"):
		u, err := url.Parse(uri)
		if err != nil {
			return nil, err
		}
		return os.ReadFile(u.Path)
	default:
		p := uri
		if !filepath.IsAbs(p) && !strings.HasPrefix(d.cfg.Location, "s3://") && !isRedisLocation(d.cfg.Location) {
			p = filepath.Join(d.cfg.Location, p)
		}
		return os.ReadFile(p)
	}
}

func parseS3URI(uri string) (bucket, key string, err error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", fmt.Errorf("parse s3 uri %q: %w", uri, err)
	}
	if u.Scheme != "s3" || u.Host == "" {
		return "", "", fmt.Errorf("not an s3://bucket/key uri: %q", uri)
	}
	return u.Host, strings.TrimPrefix(u.Path, "/"), nil
}
