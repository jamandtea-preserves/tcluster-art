// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package datapipe

import (
	"context"
	"io"
	"log/slog"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// CompletionRecord holds all data for a completed prompt, ready for emission.
type CompletionRecord struct {
	Workflow        string
	Pool            string
	PodIP           string
	PromptID        string
	Status          string
	DurationMS      int64
	PollCount       int
	APIPath         string
	Inputs          map[string]map[string]any
	OutputFilenames []string

	// FetchImage retrieves an output image from the ComfyUI pod that ran
	// the prompt. Returns a streaming body, content type, and error.
	FetchImage func(ctx context.Context, filename string) (io.ReadCloser, string, error)

	// Optional OpenAI-compat fields.
	Model          string
	N              int
	ResponseFormat string
	Size           string
	PromptText     string
}

// Emitter is the interface for emitting completion records.
// Implementations must be safe for concurrent use.
type Emitter interface {
	Emit(record CompletionRecord)
}

// Config holds settings for the data pipeline.
type Config struct {
	ImagesBucket string // S3 bucket for images; empty disables image upload.
	BufferSize   int    // Channel buffer size (default 100).
	Workers      int    // Number of worker goroutines (default 2).
}

// Pipeline uploads images to S3 asynchronously.
// It is safe to call Emit from multiple goroutines.
type Pipeline struct {
	cfg      Config
	ch       chan CompletionRecord
	s3Client *s3.Client
	logger   *slog.Logger
}

// New creates a Pipeline. Returns nil if image upload is disabled.
func New(cfg Config, logger *slog.Logger) *Pipeline {
	if cfg.ImagesBucket == "" {
		logger.Info("datapipe: images disabled, using no-op pipeline")
		return nil
	}

	if cfg.BufferSize <= 0 {
		cfg.BufferSize = 100
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 2
	}

	p := &Pipeline{
		cfg:    cfg,
		ch:     make(chan CompletionRecord, cfg.BufferSize),
		logger: logger.With("component", "datapipe"),
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		logger.Error("datapipe: failed to load AWS config, image upload disabled", "error", err)
	} else {
		p.s3Client = s3.NewFromConfig(awsCfg)
	}

	return p
}

// Start launches worker goroutines. Blocks until ctx is cancelled.
func (p *Pipeline) Start(ctx context.Context) {
	for i := 0; i < p.cfg.Workers; i++ {
		go p.worker(ctx, i)
	}
	<-ctx.Done()
}

// Emit enqueues a record for async processing. Non-blocking: drops the record
// and logs a warning if the buffer is full. Never delays the HTTP response.
func (p *Pipeline) Emit(record CompletionRecord) {
	select {
	case p.ch <- record:
	default:
		p.logger.Warn("datapipe: buffer full, dropping record",
			"prompt_id", record.PromptID,
			"workflow", record.Workflow,
		)
	}
}

func (p *Pipeline) worker(ctx context.Context, id int) {
	p.logger.Info("datapipe: worker started", "worker_id", id)
	for {
		select {
		case <-ctx.Done():
			return
		case rec := <-p.ch:
			p.process(ctx, rec)
		}
	}
}

func (p *Pipeline) process(ctx context.Context, rec CompletionRecord) {
	if p.s3Client != nil && p.cfg.ImagesBucket != "" && rec.FetchImage != nil {
		p.uploadImages(ctx, rec)
	}
}
