// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

// ProviderType is the sweep-config type name of this provider.
const ProviderType = "openai-images"

// Defaults for Params.
const (
	DefaultBaseURL   = "https://api.openai.com/v1"
	DefaultAPIKeyEnv = "OPENAI_API_KEY"
	SizeAuto         = "auto"
)

// Params are the openai-images provider's sweep-config params.
type Params struct {
	// BaseURL of the API, with or without the trailing /v1.
	// Default: https://api.openai.com/v1.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	// APIKeyEnv names the environment variable holding the API key.
	// Default: OPENAI_API_KEY. When the variable is empty no
	// Authorization header is sent (fine for a local dispatcher).
	APIKeyEnv string `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	// Model is the model name (for the platform dispatcher: a workflow
	// name). Required.
	Model string `yaml:"model" json:"model"`
	// Size is "auto" (the entry's width x height, omitted when the entry
	// has no size), an explicit "WxH", or any value the server accepts.
	// Default: auto.
	Size string `yaml:"size,omitempty" json:"size,omitempty"`
	// Quality is passed through when set.
	Quality string `yaml:"quality,omitempty" json:"quality,omitempty"`
	// ResponseFormat is passed through when set ("b64_json" or "url").
	// Both response shapes are decoded either way.
	ResponseFormat string `yaml:"response_format,omitempty" json:"response_format,omitempty"`
	// SeedParam, when set, sends the cell's seed under this field name
	// or dotted path. The OpenAI API has no seed; some servers accept
	// one. The platform dispatcher reads "extra_body.seed".
	SeedParam string `yaml:"seed_param,omitempty" json:"seed_param,omitempty"`
	// NegativePromptParam, when set, sends the entry's negative prompt
	// under this field name or dotted path. The platform dispatcher
	// reads "extra_body.negative_prompt".
	NegativePromptParam string `yaml:"negative_prompt_param,omitempty" json:"negative_prompt_param,omitempty"`
	// ExtraBody fields are merged into the top level of the request
	// body (the OpenAI SDK's extra_body convention). For edits they are
	// sent as extra form fields.
	ExtraBody map[string]any `yaml:"extra_body,omitempty" json:"extra_body,omitempty"`
	// TimeoutSeconds bounds one request, including any image download.
	// Default: 300.
	TimeoutSeconds int `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
}

var explicitSize = regexp.MustCompile(`^\d+x\d+$`)

// WithDefaults returns p with defaults filled in.
func (p Params) WithDefaults() Params {
	if p.BaseURL == "" {
		p.BaseURL = DefaultBaseURL
	}
	if p.APIKeyEnv == "" {
		p.APIKeyEnv = DefaultAPIKeyEnv
	}
	if p.Size == "" {
		p.Size = SizeAuto
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = 300
	}
	return p
}

// Validate checks the params.
func (p Params) Validate() error {
	if p.Model == "" {
		return errors.New("openai-images: params.model is required")
	}
	if p.TimeoutSeconds < 0 {
		return errors.New("openai-images: params.timeout_seconds must be >= 0")
	}
	for _, k := range []string{"model", "prompt", "n", "image"} {
		if _, ok := p.ExtraBody[k]; ok {
			return fmt.Errorf("openai-images: params.extra_body must not set %q", k)
		}
	}
	for name, path := range map[string]string{"seed_param": p.SeedParam, "negative_prompt_param": p.NegativePromptParam} {
		if path == "" {
			continue
		}
		for _, k := range strings.Split(path, ".") {
			if k == "" {
				return fmt.Errorf("openai-images: params.%s %q has an empty path segment", name, path)
			}
		}
		if top, _, _ := strings.Cut(path, "."); top == "model" || top == "prompt" || top == "n" || top == "image" {
			return fmt.Errorf("openai-images: params.%s must not target %q", name, top)
		}
	}
	return nil
}

// Backend adapts an ImagesAPI to backend.Backend.
type Backend struct {
	api    ImagesAPI
	params Params
}

// NewBackend builds a Backend for one provider block. params should
// already have defaults applied.
func NewBackend(api ImagesAPI, params Params) *Backend {
	return &Backend{api: api, params: params.WithDefaults()}
}

// Type returns the provider type.
func (b *Backend) Type() string { return ProviderType }

// BuildRequest turns one entry plus a cell config into a Request.
// Entries without a prompt are skipped.
func (b *Backend) BuildRequest(e *entry.Entry, cfg backend.Config) (Request, error) {
	if e.Prompt == "" {
		return Request{}, fmt.Errorf("%w: entry has no prompt", backend.ErrSkip)
	}
	req := Request{
		Model:          b.params.Model,
		Prompt:         e.Prompt,
		Size:           b.size(e),
		Quality:        b.params.Quality,
		ResponseFormat: b.params.ResponseFormat,
		Seed:           cfg.EffectiveSeed(e),
		SeedParam:      b.params.SeedParam,
		Extra:          b.params.ExtraBody,

		NegativePrompt:      e.NegativePrompt,
		NegativePromptParam: b.params.NegativePromptParam,
	}
	if len(cfg.InputImages) > 0 {
		img := cfg.InputImages[0]
		req.Image = &Image{Bytes: img.Bytes, Filename: img.Filename, ContentType: img.ContentType}
	}
	return req, nil
}

func (b *Backend) size(e *entry.Entry) string {
	if b.params.Size != SizeAuto {
		return b.params.Size
	}
	if e.Width > 0 && e.Height > 0 {
		return fmt.Sprintf("%dx%d", e.Width, e.Height)
	}
	return ""
}

// Generate sends one request and returns the image.
func (b *Backend) Generate(ctx context.Context, e *entry.Entry, cfg backend.Config) (*backend.Output, error) {
	req, err := b.BuildRequest(e, cfg)
	if err != nil {
		return nil, err
	}
	submittedAt := time.Now().UTC()
	res, err := b.api.Generate(ctx, req)
	if err != nil {
		return nil, err
	}
	completedAt := time.Now().UTC()

	meta := map[string]any{
		"model":       req.Model,
		"endpoint":    res.Endpoint,
		"duration_ms": completedAt.Sub(submittedAt).Milliseconds(),
	}
	if req.Size != "" {
		meta["size"] = req.Size
	}
	if res.RevisedPrompt != "" {
		meta["revised_prompt"] = res.RevisedPrompt
	}
	if len(cfg.InputImages) > 1 {
		meta["note"] = fmt.Sprintf("entry has %d input images; only the first was sent", len(cfg.InputImages))
	}
	if w, h, format, ok := imgutil.Info(res.Bytes); ok {
		meta["width"], meta["height"], meta["format"] = w, h, format
	}

	sum := sha256.Sum256(res.Bytes)
	return &backend.Output{
		Bytes:         res.Bytes,
		SHA256:        fmt.Sprintf("%x", sum),
		Provider:      ProviderType,
		ProviderJobID: res.RequestID,
		SubmittedAt:   submittedAt,
		CompletedAt:   completedAt,
		Metadata:      meta,
	}, nil
}

// ParseSize splits an explicit "WxH" size. ok is false for anything
// else (including "auto").
func ParseSize(s string) (w, h int, ok bool) {
	if !explicitSize.MatchString(s) {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(s, "%dx%d", &w, &h); err != nil {
		return 0, 0, false
	}
	return w, h, true
}
