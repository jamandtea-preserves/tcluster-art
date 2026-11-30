// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gopkg.in/yaml.v3"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/source"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

// runHarvest implements "imgevals harvest": read the dispatcher's event
// stream for a time window and save the completed jobs as an eval set
// under <work-dir>/eval-sets/<set-id>.
func runHarvest(args []string) error {
	fs := flag.NewFlagSet("imgevals harvest", flag.ContinueOnError)
	events := fs.String("events", "", "event stream location: redis[s]://[user:pass@]host:port[/db][?stream=jobs:events], s3://bucket/prefix, or a local directory (required; REDIS_PASSWORD supplies a Redis password)")
	blobsDir := fs.String("blobs-dir", "", "local mirror for s3:// image URIs in events, laid out <dir>/<bucket>/<key>")
	from := fs.String("from", "", "start of window: RFC3339, YYYY-MM-DD, 'today', or a duration ago like '24h' (required)")
	to := fs.String("to", "", "end of window, same formats (default: now)")
	workflows := fs.String("workflows", "", "comma-separated workflow filter (default: all)")
	fieldsPath := fs.String("fields", "", "YAML file mapping workflow name to prompt/size/seed node fields")
	setID := fs.String("set-id", "", "eval set ID (default: harvest-<timestamp>)")
	workDir := fs.String("work-dir", "./work", "working directory (eval sets go in <work-dir>/eval-sets)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *events == "" {
		return fmt.Errorf("--events is required (redis://host:port, s3://bucket/prefix, or a local directory)")
	}

	cfg := source.EventsConfig{Location: *events, BlobsDir: *blobsDir, SetID: *setID}
	var err error
	if cfg.From, err = parseTimeArg(*from); err != nil {
		return fmt.Errorf("--from: %w", err)
	}
	if *to != "" {
		if cfg.To, err = parseTimeArg(*to); err != nil {
			return fmt.Errorf("--to: %w", err)
		}
	}
	if *workflows != "" {
		cfg.Workflows = strings.Split(*workflows, ",")
	}
	if *fieldsPath != "" {
		if cfg.Fields, err = loadFieldMaps(*fieldsPath); err != nil {
			return err
		}
	}
	if cfg.SetID == "" {
		cfg.SetID = "harvest-" + time.Now().UTC().Format("20060102-150405")
	}

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	setStore := store.NewLocalSetStore(filepath.Join(*workDir, "eval-sets"))
	mem, err := harvestInto(ctx, cfg, setStore, logger)
	if err != nil {
		return err
	}
	set := mem.Set

	fmt.Fprintf(stdout, "Harvested: %s\n", set.ID)
	fmt.Fprintf(stdout, "  entries: %d\n", set.Stats.EntryCount)
	wfs := make([]string, 0, len(set.Stats.ByWorkflow))
	for wf := range set.Stats.ByWorkflow {
		wfs = append(wfs, wf)
	}
	sort.Strings(wfs)
	for _, wf := range wfs {
		fmt.Fprintf(stdout, "  %s: %d\n", wf, set.Stats.ByWorkflow[wf])
	}
	fmt.Fprintf(stdout, "  location: %s\n", filepath.Join(setStore.Root(), set.ID))
	return nil
}

// harvestInto loads a dispatcher-events source and writes the set into
// the local set store. An S3 client is created only when the events or
// their images may live in S3.
func harvestInto(ctx context.Context, cfg source.EventsConfig, setStore *store.LocalSetStore, logger *slog.Logger) (*store.MemSet, error) {
	var s3Client source.S3API
	src := source.NewDispatcherEvents(cfg, nil, logger)
	if src.NeedsS3() {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			if strings.HasPrefix(cfg.Location, "s3://") {
				return nil, fmt.Errorf("load AWS config: %w (set AWS credentials in the environment or ~/.aws)", err)
			}
			logger.Warn("aws: no config; s3:// image URIs will fail (set --blobs-dir to read a local mirror)", "error", err)
		} else {
			s3Client = s3.NewFromConfig(awsCfg)
		}
		src = source.NewDispatcherEvents(cfg, s3Client, logger)
	}
	mem, err := src.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err := mem.Write(setStore); err != nil {
		return nil, fmt.Errorf("write eval set: %w", err)
	}
	return mem, nil
}

// loadFieldMaps reads a YAML map of workflow name ("*" for the default)
// to source.FieldMap.
func loadFieldMaps(path string) (map[string]source.FieldMap, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read fields: %w", err)
	}
	var out map[string]source.FieldMap
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("parse fields %s: %w", path, err)
	}
	for wf, fm := range out {
		if err := fm.Validate(); err != nil {
			return nil, fmt.Errorf("fields[%s]: %w", wf, err)
		}
	}
	return out, nil
}

func parseTimeArg(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("required")
	}
	now := time.Now().UTC()
	if s == "today" {
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot parse %q (try RFC3339, 2006-01-02, 'today', or '24h')", s)
}
