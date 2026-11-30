// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package backend defines the interface every image-generation provider
// satisfies, so the run orchestrator can treat them uniformly.
//
// Each provider package keeps its own richer native client (the
// dispatcher's jobs API, an OpenAI-compatible images API). A Backend in
// that package turns one *entry.Entry plus a Config into one Output by
// running the native flow (build request, submit, wait, fetch). That
// wrapper is where request shaping, uploads and decoding live.
package backend

import (
	"context"
	"errors"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
)

// ErrSkip marks a cell the provider cannot run for this entry (no
// prompt for a prompt-only provider, no native block for exact replay,
// a template placeholder the entry cannot fill). The orchestrator
// records such cells as skipped, not failed, and the run carries on.
// Providers wrap it with a reason: fmt.Errorf("%w: entry has no prompt", ErrSkip).
var ErrSkip = errors.New("skip")

// Backend is the one-shot generation seam: given one entry plus a
// per-cell configuration, produce one output.
type Backend interface {
	// Type is the provider type recorded on runs and cells (for example
	// "comfyui-jobs" or "openai-images"). Several provider blocks in one
	// sweep can share a type with different params.
	Type() string

	// Generate runs one entry against the provider and blocks until the
	// image bytes are in hand. Return an error wrapping ErrSkip for
	// "cannot run this entry"; any other error fails the cell.
	Generate(ctx context.Context, e *entry.Entry, cfg Config) (*Output, error)
}

// Config carries per-cell generation inputs that vary across cells.
// Provider settings that are fixed for a column live in the provider's
// own params, decoded when the backend is built.
type Config struct {
	// Seed overrides the entry's own seed when the sweep lists seeds.
	// Nil means "use the entry's seed".
	Seed *int64

	// InputImages holds the entry's input image bytes, in entry order,
	// when the orchestrator could load them.
	InputImages []InputImage
}

// EffectiveSeed returns the cell's seed: the sweep override when set,
// otherwise the entry's own seed (which may be nil).
func (c Config) EffectiveSeed(e *entry.Entry) *int64 {
	if c.Seed != nil {
		return c.Seed
	}
	if e != nil {
		return e.Seed
	}
	return nil
}

// InputImage is one decoded input image: its bytes plus what an upload
// endpoint needs (filename for multipart, content type for the header).
type InputImage struct {
	Bytes       []byte
	Filename    string // e.g., "sketch.png"
	ContentType string // e.g., "image/png"
}

// Output is what a successful Generate returns. Bytes is the rendered
// image; SHA256 is the hex digest of those bytes; ProviderJobID is the
// upstream job ID (for tracing); Metadata captures workflow SHA,
// provider-side seed and so on. Nothing in Metadata is load-bearing for
// the orchestrator: it is kept for the report and MLflow.
type Output struct {
	Bytes         []byte
	SHA256        string
	Provider      string
	ProviderJobID string
	SubmittedAt   time.Time
	CompletedAt   time.Time
	Metadata      map[string]any
}
