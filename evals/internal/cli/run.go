// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/mlflow"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/run"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/source"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/sweep"
)

// EnvMLflowTrackingURI turns on MLflow logging when set.
const EnvMLflowTrackingURI = "MLFLOW_TRACKING_URI"

// runSweep implements "imgevals run <sweep.yaml>": load the sweep,
// resolve the eval set and providers, run every cell, and write the
// report.
//
// Live endpoints and keys come from the environment, not the YAML:
//
//	DISPATCHER_URL       base URL of the dispatcher (comfyui-jobs)
//	DISPATCHER_API_KEY   optional, sent as X-API-Key
//	<params.api_key_env> per openai-images provider (default OPENAI_API_KEY)
//	MLFLOW_TRACKING_URI  optional; enables MLflow logging and caching
func runSweep(args []string) error {
	fs := flag.NewFlagSet("imgevals run", flag.ContinueOnError)
	sweepFlag := fs.String("sweep", "", "path to the sweep YAML (or pass it as the argument)")
	workDir := fs.String("work-dir", "./work", "working directory: eval-sets/ and runs/ live here")
	runID := fs.String("run-id", "", "run ID (default: run-<timestamp>); reuse one to resume a run")
	concurrency := fs.Int("concurrency", 4, "cells generated in parallel")
	storeURI := fs.String("store", "", "also mirror runs to S3: s3://bucket/prefix")
	fake := fs.Bool("fake", false, "use every provider's offline fake (no network)")
	noCache := fs.Bool("no-cache", false, "regenerate every cell, ignoring earlier results")
	pollInterval := fs.Duration("poll-interval", 2*time.Second, "dispatcher job poll interval")

	pos, err := parseWithPositional(fs, args)
	if err != nil {
		return err
	}
	sweepPath := *sweepFlag
	if sweepPath == "" {
		sweepPath = pos
	} else if pos != "" {
		return fmt.Errorf("give the sweep either as --sweep or as the argument, not both")
	}
	if sweepPath == "" {
		fs.Usage()
		return fmt.Errorf("a sweep YAML is required")
	}
	if *storeURI != "" && !strings.HasPrefix(*storeURI, "s3://") {
		return fmt.Errorf("--store must be an s3://bucket/prefix URI (runs are always written locally too)")
	}

	cfg, err := sweep.Load(sweepPath)
	if err != nil {
		return err
	}

	factory := &run.ProviderFactory{PollInterval: *pollInterval, ForceFake: *fake}
	providers, err := factory.Build(cfg.Providers)
	if err != nil {
		return err
	}

	ctx := context.Background()

	// Run directory and log file first, so eval-set resolution (which
	// may harvest) is logged too.
	outputDir := cfg.Output.Dir
	if outputDir == "" {
		outputDir = filepath.Join(*workDir, "runs")
	}
	id := *runID
	if id == "" {
		// A generated ID must not collide with an existing run (two runs
		// in the same second); an explicit --run-id resumes on purpose.
		base := "run-" + time.Now().UTC().Format("20060102-150405")
		id = base
		for n := 2; ; n++ {
			if _, err := os.Stat(filepath.Join(outputDir, id)); os.IsNotExist(err) {
				break
			}
			id = fmt.Sprintf("%s-%d", base, n)
		}
	}
	if err := source.ValidateID("run", id); err != nil {
		return err
	}
	runDir := filepath.Join(outputDir, id)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}
	logFile, err := os.OpenFile(filepath.Join(runDir, "run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open run.log: %w", err)
	}
	defer logFile.Close()
	logger := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, logFile), &slog.HandlerOptions{Level: slog.LevelInfo}))

	sets, setID, err := resolveEvalSet(ctx, cfg, *workDir, logger)
	if err != nil {
		return err
	}

	// Run store: local by default; local plus an S3 mirror on request.
	localStore := run.NewLocalStore(outputDir)
	var runStore run.Store = localStore
	var s3Client *s3.Client
	if *storeURI != "" {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return fmt.Errorf("--store: load AWS config: %w", err)
		}
		s3Client = s3.NewFromConfig(awsCfg)
		s3Store, err := run.NewS3Store(ctx, s3Client, *storeURI)
		if err != nil {
			return fmt.Errorf("--store: %w", err)
		}
		runStore = run.NewCompositeStore(localStore, s3Store, logger)
		logger.Info("s3: run artifacts will mirror to", "uri", *storeURI)
	}

	// MLflow is optional: on when MLFLOW_TRACKING_URI is set.
	tracker := run.NewTracker(mlflow.NewClient(os.Getenv(EnvMLflowTrackingURI)), logger)
	if !tracker.Active() {
		logger.Info("mlflow: " + EnvMLflowTrackingURI + " not set; skipping MLflow (local cache still applies)")
	}

	opts := run.Options{
		Concurrency: *concurrency,
		HarnessSHA:  Version,
		Tracker:     tracker,
		NoCache:     *noCache,
		Logger:      logger,
	}
	if s3Client != nil {
		opts.S3Fetcher = s3Client
	}
	runner := run.NewRunner(cfg, setID, sets, runStore, providers, opts)

	executed, err := runner.Run(ctx, id)
	if err != nil {
		return err
	}
	if err := run.FinalizeReports(ctx, runStore, sets, tracker, executed.ID, sweepPath); err != nil {
		return fmt.Errorf("finalize reports: %w", err)
	}

	fmt.Fprintf(stdout, "Run complete: %s\n", executed.ID)
	fmt.Fprintf(stdout, "  cells=%d completed=%d cached=%d failed=%d skipped=%d\n",
		executed.Stats.Cells, executed.Stats.Completed, executed.Stats.Cached,
		executed.Stats.Failed, executed.Stats.Skipped)
	fmt.Fprintf(stdout, "  report: %s\n", filepath.Join(runStore.RunDir(executed.ID), "report", "report.html"))
	return nil
}

// resolveEvalSet returns a reader for the sweep's eval set and its ID.
//
//   - source: file loads the YAML set into memory.
//   - source: dispatcher-events reads a harvested set from
//     <work-dir>/eval-sets. If it is not there and eval_set.events is
//     set, it is harvested first.
func resolveEvalSet(ctx context.Context, cfg *sweep.Config, workDir string, logger *slog.Logger) (store.SetReader, string, error) {
	switch {
	case cfg.EvalSet.File != nil:
		src := &source.FileSource{Path: cfg.ResolvePath(cfg.EvalSet.File.Path)}
		mem, err := src.Load(ctx)
		if err != nil {
			return nil, "", err
		}
		return mem, mem.Set.ID, nil

	case cfg.EvalSet.Events != nil:
		ev := cfg.EvalSet.Events
		setStore := store.NewLocalSetStore(filepath.Join(workDir, "eval-sets"))
		if setStore.HasSet(ev.ID) {
			return setStore, ev.ID, nil
		}
		if ev.Events == "" {
			return nil, "", fmt.Errorf("eval set %q not found under %s; run \"imgevals harvest --set-id %s ...\" first, or set eval_set.events to harvest on first use",
				ev.ID, setStore.Root(), ev.ID)
		}
		ec := source.EventsConfig{
			Location:  cfg.ResolvePath(ev.Events),
			BlobsDir:  cfg.ResolvePath(ev.BlobsDir),
			Workflows: ev.Workflows,
			SetID:     ev.ID,
			Fields:    ev.Fields,
		}
		var err error
		if ec.From, err = parseTimeArg(ev.From); err != nil {
			return nil, "", fmt.Errorf("eval_set.from: %w", err)
		}
		if ev.To != "" {
			if ec.To, err = parseTimeArg(ev.To); err != nil {
				return nil, "", fmt.Errorf("eval_set.to: %w", err)
			}
		}
		logger.Info("eval set not harvested yet; harvesting", "id", ev.ID, "events", source.RedactLocation(ec.Location))
		if _, err := harvestInto(ctx, ec, setStore, logger); err != nil {
			return nil, "", err
		}
		return setStore, ev.ID, nil
	}
	return nil, "", fmt.Errorf("sweep: eval_set has no source")
}
