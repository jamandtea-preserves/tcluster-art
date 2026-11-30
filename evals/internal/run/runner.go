// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"gopkg.in/yaml.v3"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/sweep"
)

// Runner executes a sweep: loads the eval set, fans cells out over
// providers, writes cell metadata and outputs, logs to MLflow (best
// effort), and finalizes run.yaml.
type Runner struct {
	cfg         *sweep.Config
	setID       string
	sets        store.SetReader
	runStore    Store
	providers   []ResolvedProvider
	tracker     *Tracker
	s3Fetcher   S3API
	concurrency int
	harnessSHA  string
	noCache     bool
	logger      *slog.Logger
}

// Options carries optional knobs.
type Options struct {
	Concurrency int      // default 4
	HarnessSHA  string   // default "dev"
	Tracker     *Tracker // optional MLflow tracker; nil = no MLflow
	// S3Fetcher is used when an MLflow cache hit's local file is gone
	// but its S3 URI is set (the cross-machine cache path). If nil,
	// such hits regenerate instead.
	S3Fetcher S3API
	// NoCache regenerates every cell, ignoring prior results.
	NoCache bool
	Logger  *slog.Logger
}

// NewRunner constructs a Runner for the eval set setID, read through
// sets. Build providers with ProviderFactory first, so wiring concerns
// stay in the CLI.
func NewRunner(
	cfg *sweep.Config,
	setID string,
	sets store.SetReader,
	runStore Store,
	providers []ResolvedProvider,
	opts Options,
) *Runner {
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = 4
	}
	harnessSHA := opts.HarnessSHA
	if harnessSHA == "" {
		harnessSHA = "dev"
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	tracker := opts.Tracker
	if tracker == nil {
		tracker = NewTracker(nil, logger) // no-op tracker
	}
	return &Runner{
		cfg:         cfg,
		setID:       setID,
		sets:        sets,
		runStore:    runStore,
		providers:   providers,
		tracker:     tracker,
		s3Fetcher:   opts.S3Fetcher,
		concurrency: concurrency,
		harnessSHA:  harnessSHA,
		noCache:     opts.NoCache,
		logger:      logger,
	}
}

// Run executes the sweep end to end and returns the finalized Run.
func (r *Runner) Run(ctx context.Context, runID string) (*Run, error) {
	set, err := r.sets.ReadSet(r.setID)
	if err != nil {
		return nil, fmt.Errorf("read eval set %s: %w", r.setID, err)
	}

	setEntries := set.Entries
	if r.cfg.EvalSet.Limit > 0 && r.cfg.EvalSet.Limit < len(setEntries) {
		setEntries = setEntries[:r.cfg.EvalSet.Limit]
	}

	// Load every entry up front: cell IDs need each entry's digest,
	// which covers its input images' bytes.
	entries := make([]*entry.Entry, 0, len(setEntries))
	for _, se := range setEntries {
		e, err := r.sets.ReadEntry(set.ID, se.ID)
		if err != nil {
			return nil, fmt.Errorf("read entry %s: %w", se.ID, err)
		}
		r.fillInputHashes(set.ID, e)
		entries = append(entries, e)
	}

	run := &Run{
		ID:               runID,
		SweepName:        r.cfg.Name,
		SweepDescription: strings.TrimSpace(r.cfg.Description),
		EvalSetID:        set.ID,
		EvalSetVersion:   set.Version,
		StartedAt:        time.Now().UTC(),
		HarnessSHA:       r.harnessSHA,
		MLflowExperiment: r.cfg.MLflow.Experiment,
		Providers:        r.providerSpecs(),
		Seeds:            r.cfg.Seeds,
	}

	cells := r.enumerateCells(set.ID, set.Version, entries)
	run.Stats.Cells = len(cells)

	if err := r.runStore.CreateRun(run); err != nil {
		return nil, fmt.Errorf("create run: %w", err)
	}

	// Best-effort MLflow parent run; failures disable the tracker for
	// the rest of the sweep but do not abort it.
	r.tracker.StartParent(ctx, run)
	_ = r.runStore.UpdateRun(run) // record MLflowParentRun

	// Log the eval set as an MLflow dataset input, so MLflow groups runs
	// over the same content.
	r.logEvalSetInput(ctx, set, entries)

	r.logger.Info("run starting",
		"run_id", runID,
		"sweep", r.cfg.Name,
		"eval_set", set.ID,
		"entries", len(entries),
		"providers", len(r.providers),
		"cells", len(cells),
	)

	workCh := make(chan *cellPlan, len(cells))
	for _, c := range cells {
		workCh <- c
	}
	close(workCh)

	var mu sync.Mutex
	var wg sync.WaitGroup
	executed := make([]*Cell, 0, len(cells))
	for i := 0; i < r.concurrency; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			log := r.logger.With("worker", workerID)
			for plan := range workCh {
				cell := r.executeCell(ctx, runID, plan, log)
				mu.Lock()
				executed = append(executed, cell)
				switch cell.Status {
				case CellCompleted:
					run.Stats.Completed++
				case CellCached:
					run.Stats.Cached++
				case CellSkipped:
					run.Stats.Skipped++
				default:
					run.Stats.Failed++
				}
				progressStep := len(executed)
				mu.Unlock()

				// Live progress to MLflow, outside the mutex so the
				// HTTP round trip does not block other workers.
				r.tracker.LogProgress(ctx, progressStep, cell)
			}
		}(i)
	}
	wg.Wait()

	run.CompletedAt = time.Now().UTC()
	if err := r.runStore.UpdateRun(run); err != nil {
		return nil, fmt.Errorf("finalize run: %w", err)
	}
	r.tracker.FinalizeParent(ctx, run, executed)

	r.logger.Info("run complete",
		"run_id", runID,
		"cells", run.Stats.Cells,
		"completed", run.Stats.Completed,
		"cached", run.Stats.Cached,
		"failed", run.Stats.Failed,
		"skipped", run.Stats.Skipped,
	)
	return run, nil
}

// cellPlan is one scheduled cell: the input a worker picks up.
type cellPlan struct {
	cellID   string
	entry    *entry.Entry
	digest   string
	provider ResolvedProvider
	seed     *int64
}

// enumerateCells builds the plan list. Seed policy: no sweep seeds means
// one cell per (entry, provider) using the entry's own seed; otherwise
// one cell per (entry, provider, seed) with the sweep seed overriding.
func (r *Runner) enumerateCells(setID string, setVersion int, entries []*entry.Entry) []*cellPlan {
	var seeds []*int64
	if len(r.cfg.Seeds) == 0 {
		seeds = []*int64{nil}
	} else {
		seeds = make([]*int64, len(r.cfg.Seeds))
		for i, s := range r.cfg.Seeds {
			seed := s
			seeds[i] = &seed
		}
	}

	cells := make([]*cellPlan, 0, len(entries)*len(r.providers)*len(seeds))
	for _, e := range entries {
		digest := e.Digest()
		for _, p := range r.providers {
			for _, seed := range seeds {
				cells = append(cells, &cellPlan{
					cellID:   ComputeCellID(setID, setVersion, e.ID, digest, p.Spec.ID, p.BlockHash, seed),
					entry:    e,
					digest:   digest,
					provider: p,
					seed:     seed,
				})
			}
		}
	}
	return cells
}

// executeCell runs one cell and writes its result. It always writes the
// cell's meta.yaml, even on skip or failure, so the report accounts for
// every planned cell.
func (r *Runner) executeCell(ctx context.Context, runID string, plan *cellPlan, log *slog.Logger) *Cell {
	e := plan.entry
	log = log.With(
		"cell_id", plan.cellID[:12],
		"entry_id", e.ID,
		"provider", plan.provider.Spec.ID,
	)

	cell := &Cell{
		ID:            plan.cellID,
		RunID:         runID,
		EntryID:       e.ID,
		EntryDigest:   plan.digest,
		ProviderID:    plan.provider.Spec.ID,
		ProviderType:  plan.provider.Spec.Type,
		ProviderLabel: plan.provider.Spec.Label,
		Seed:          plan.seed,
		Status:        CellRunning,
	}

	// Open an MLflow cell run up front, so every cell (cached or fresh)
	// appears under this sweep's parent run.
	r.tracker.StartCell(ctx, cell, fmt.Sprintf("%s/%s", e.ID, plan.provider.Spec.ID))

	inputs := r.loadInputImages(e)

	if !r.noCache {
		if done := r.tryCache(ctx, runID, cell, inputs, log); done {
			return cell
		}
	}

	cfg := backend.Config{Seed: plan.seed, InputImages: inputs}
	cell.SubmittedAt = time.Now().UTC()
	out, err := plan.provider.Backend.Generate(ctx, e, cfg)
	cell.CompletedAt = time.Now().UTC()
	cell.LatencyMS = cell.CompletedAt.Sub(cell.SubmittedAt).Milliseconds()

	if err != nil {
		if errors.Is(err, backend.ErrSkip) {
			log.Info("skipping cell", "reason", err.Error())
			cell.Status = CellSkipped
			cell.SkipReason = strings.TrimPrefix(err.Error(), backend.ErrSkip.Error()+": ")
		} else {
			log.Error("generate", "error", err)
			cell.Status = CellFailed
			cell.Error = err.Error()
		}
		_ = r.runStore.WriteCell(runID, cell, nil)
		r.tracker.FinalizeCell(ctx, cell, r.cellOutputPaths(cell))
		return cell
	}

	cell.Status = CellCompleted
	cell.ProviderJobID = out.ProviderJobID
	cell.OutputSHA256 = out.SHA256
	cell.OutputPath = fmt.Sprintf("cells/%s/output.png", plan.cellID)
	cell.Metadata = out.Metadata
	cell.SubmittedAt = out.SubmittedAt
	cell.CompletedAt = out.CompletedAt
	cell.LatencyMS = out.CompletedAt.Sub(out.SubmittedAt).Milliseconds()

	if err := r.runStore.WriteCell(runID, cell, out.Bytes); err != nil {
		log.Error("write cell", "error", err)
		cell.Status = CellFailed
		cell.Error = fmt.Sprintf("write cell: %v", err)
		r.tracker.FinalizeCell(ctx, cell, r.cellOutputPaths(cell))
		return cell
	}
	r.stageInput(runID, cell, inputs, log)
	r.tracker.FinalizeCell(ctx, cell, r.cellOutputPaths(cell))

	log.Info("cell complete", "latency_ms", cell.LatencyMS, "sha256", out.SHA256[:12])
	return cell
}

// tryCache serves the cell from a prior result when one exists: first
// the local run store (any earlier run in the same runs directory),
// then MLflow (a prior run tagged with this cell ID, bytes reachable
// locally or in S3). The bytes are copied into this run so it is
// self-contained. LatencyMS carries the original generation's latency
// forward, so reports show "cached (6.7s)" rather than "cached (0.0s)".
// Returns true when the cell was served.
func (r *Runner) tryCache(ctx context.Context, runID string, cell *Cell, inputs []backend.InputImage, log *slog.Logger) bool {
	var (
		data   []byte
		source string
		prior  *Cell
		hit    CacheHit
	)
	if finder, ok := r.runStore.(CellFinder); ok {
		if priorRun, c, found := finder.FindCompletedCell(cell.ID); found {
			if b, err := r.runStore.ReadCellOutput(priorRun, cell.ID); err == nil {
				data, source, prior = b, "local:"+priorRun, c
			}
		}
	}
	if data == nil {
		if h, ok := r.tracker.LookupCacheHit(ctx, cell.ID); ok {
			b, src, err := r.fetchCachedBytes(ctx, h)
			if err != nil {
				log.Warn("cache hit registered but bytes unreachable; regenerating",
					"local", h.LocalPath, "s3", h.S3URI, "error", err)
				return false
			}
			data, source, hit = b, src, h
		}
	}
	if data == nil {
		return false
	}

	cell.Status = CellCached
	cell.OutputPath = fmt.Sprintf("cells/%s/output.png", cell.ID)
	cell.CompletedAt = time.Now().UTC()
	cell.SubmittedAt = cell.CompletedAt
	if prior != nil {
		cell.OutputSHA256 = prior.OutputSHA256
		cell.LatencyMS = prior.LatencyMS
		cell.ProviderJobID = prior.ProviderJobID
		cell.Metadata = prior.Metadata
	} else {
		cell.OutputSHA256 = hit.SHA256
		cell.LatencyMS = hit.LatencyMS
	}
	if err := r.runStore.WriteCell(runID, cell, data); err != nil {
		log.Warn("cache hit but local write failed; regenerating", "error", err)
		cell.Status = CellRunning
		cell.OutputSHA256, cell.OutputPath, cell.LatencyMS = "", "", 0
		cell.ProviderJobID, cell.Metadata = "", nil
		return false
	}
	r.stageInput(runID, cell, inputs, log)
	log.Info("cell cached", "original_latency_ms", cell.LatencyMS, "source", source)
	r.tracker.FinalizeCell(ctx, cell, r.cellOutputPaths(cell))
	return true
}

// stageInput copies the entry's first input image next to the cell
// output, so a reviewer opening one cell (locally or in MLflow) sees
// input and output together. Best effort.
func (r *Runner) stageInput(runID string, cell *Cell, inputs []backend.InputImage, log *slog.Logger) {
	if len(inputs) == 0 || cell.OutputPath == "" {
		return
	}
	p := filepath.Join(r.runStore.RunDir(runID), filepath.Dir(cell.OutputPath), "input.png")
	if err := os.WriteFile(p, inputs[0].Bytes, 0o644); err != nil {
		log.Debug("stage input.png failed (non-fatal)", "error", err)
	}
}

// fillInputHashes sets SHA256 on input images that lack one (older
// stored sets), so the entry digest reflects the image bytes.
func (r *Runner) fillInputHashes(setID string, e *entry.Entry) {
	for i := range e.InputImages {
		if e.InputImages[i].SHA256 != "" {
			continue
		}
		if b, err := r.sets.ReadInputImage(setID, e.ID, i); err == nil {
			e.InputImages[i].SHA256 = sha256Hex(b)
		}
	}
}

// logEvalSetInput logs the eval set as an MLflow dataset input on the
// parent run. The digest is the set's content identity: the manifest
// (minus volatile fields) plus each entry's digest, so two copies of the
// same set on different machines group together in MLflow.
func (r *Runner) logEvalSetInput(ctx context.Context, set *entry.EvalSet, entries []*entry.Entry) {
	manifestCopy := *set
	manifestCopy.Entries = nil
	manifestCopy.Stats = entry.SetStats{}
	manifestCopy.CreatedAt = time.Time{}
	manifestCopy.Source.URI = ""
	manifestBytes, err := yaml.Marshal(&manifestCopy)
	if err != nil {
		r.logger.Warn("mlflow: eval-set digest: marshal manifest failed (non-fatal)", "error", err)
		return
	}
	pairs := make([]EntrySHAPair, 0, len(entries))
	for _, e := range entries {
		pairs = append(pairs, EntrySHAPair{ID: e.ID, SHA256: e.Digest()})
	}
	sourceType := set.Source.Kind
	if sourceType == "" {
		sourceType = "local"
	}
	r.tracker.LogEvalSetInput(ctx, set.ID, manifestBytes, pairs, sourceType, set.Source.URI)
}

// fetchCachedBytes resolves an MLflow cache hit's bytes, preferring the
// local file and falling back to S3. Returns a source label for logs.
func (r *Runner) fetchCachedBytes(ctx context.Context, hit CacheHit) ([]byte, string, error) {
	if hit.LocalPath != "" {
		data, err := os.ReadFile(hit.LocalPath)
		if err == nil {
			return data, "mlflow:local", nil
		}
		r.logger.Debug("cache: local read failed, trying s3", "path", hit.LocalPath, "error", err)
	}
	if hit.S3URI == "" || r.s3Fetcher == nil {
		return nil, "", fmt.Errorf("no reachable cache source (local=%q s3=%q fetcher=%v)",
			hit.LocalPath, hit.S3URI, r.s3Fetcher != nil)
	}
	bucket, key, err := parseS3URI(hit.S3URI)
	if err != nil {
		return nil, "", fmt.Errorf("parse cache s3 uri: %w", err)
	}
	out, err := r.s3Fetcher.GetObject(ctx, &s3.GetObjectInput{
		Bucket: awsString(bucket),
		Key:    awsString(key),
	})
	if err != nil {
		return nil, "", fmt.Errorf("s3 get %s: %w", hit.S3URI, err)
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read s3 body: %w", err)
	}
	return data, "mlflow:s3", nil
}

// loadInputImages reads all of the entry's input images that have
// bytes. Missing bytes are logged at debug level and skipped.
func (r *Runner) loadInputImages(e *entry.Entry) []backend.InputImage {
	var out []backend.InputImage
	for i, in := range e.InputImages {
		data, err := r.sets.ReadInputImage(r.setID, e.ID, i)
		if err != nil {
			r.logger.Debug("input image unavailable", "entry_id", e.ID, "index", i, "error", err)
			continue
		}
		out = append(out, backend.InputImage{Bytes: data, Filename: in.Filename, ContentType: in.ContentType})
	}
	return out
}

// cellOutputPaths builds the paths the tracker logs as MLflow params.
// LocalPath is the absolute on-disk path; S3URI is set when the run
// store mirrors to S3. Either may be empty.
func (r *Runner) cellOutputPaths(cell *Cell) CellOutputPaths {
	var paths CellOutputPaths
	if cell.OutputPath != "" {
		p := filepath.Join(r.runStore.Root(), cell.RunID, cell.OutputPath)
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		paths.LocalPath = p
	}
	if provider, ok := r.runStore.(S3URIProvider); ok {
		paths.S3URI = provider.S3URIForCellOutput(cell.RunID, cell.ID)
	}
	return paths
}

// awsString avoids pulling in the aws package for one helper.
func awsString(s string) *string { return &s }

// providerSpecs records the resolved providers in run.yaml.
func (r *Runner) providerSpecs() []ProviderSpec {
	specs := make([]ProviderSpec, len(r.providers))
	for i, p := range r.providers {
		specs[i] = ProviderSpec{
			ID:        p.Spec.ID,
			Type:      p.Spec.Type,
			Label:     p.Spec.Label,
			Fake:      p.Spec.Fake,
			BlockHash: p.BlockHash,
			Params:    p.Params,
		}
	}
	return specs
}
