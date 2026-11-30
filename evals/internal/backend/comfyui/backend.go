// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

// ProviderType is the sweep-config type name of this provider.
const ProviderType = "comfyui-jobs"

// ErrNoOutput signals a completed job that produced no output
// artifacts. Distinct from a plain failure so the report can show the
// shape of the problem.
var ErrNoOutput = errors.New("completed job produced no outputs")

// Params are the comfyui-jobs provider's sweep-config params.
//
// The provider runs in one of two modes:
//
//   - Native replay (no Inputs template): resubmit the entry's native
//     block exactly. Workflow, when set, overrides the entry's workflow
//     name (the target must use the same node IDs). Entries without a
//     native block are skipped.
//   - Template (Inputs set): build the request from the entry's
//     normalized fields. Workflow is required. String values that are
//     placeholders ({{prompt}}, {{negative_prompt}}, {{width}},
//     {{height}}, {{seed}}, {{input_image}}, {{input_image.N}}) are
//     replaced with the entry's values; see ExpandTemplate.
type Params struct {
	Workflow string                    `yaml:"workflow,omitempty" json:"workflow,omitempty"`
	Inputs   map[string]map[string]any `yaml:"inputs,omitempty" json:"inputs,omitempty"`

	// SeedFields names the input fields a sweep-level seed overrides in
	// native mode. Default: ["seed", "noise_seed"].
	SeedFields []string `yaml:"seed_fields,omitempty" json:"seed_fields,omitempty"`

	// Labels are attached to every submitted job, merged over the
	// entry's own labels.
	Labels map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`

	// DeadlineSeconds, when set, is passed to the dispatcher as the
	// job's deadline.
	DeadlineSeconds int `yaml:"deadline_seconds,omitempty" json:"deadline_seconds,omitempty"`
}

// Validate checks params that do not depend on an entry.
func (p Params) Validate() error {
	if len(p.Inputs) > 0 && p.Workflow == "" {
		return errors.New("comfyui-jobs: params.workflow is required when params.inputs is set")
	}
	if p.DeadlineSeconds < 0 {
		return errors.New("comfyui-jobs: params.deadline_seconds must be >= 0")
	}
	return validateTemplate(p.Inputs)
}

func (p Params) seedFields() []string {
	if len(p.SeedFields) > 0 {
		return p.SeedFields
	}
	return []string{"seed", "noise_seed"}
}

// Backend wraps a Dispatcher to satisfy backend.Backend: one Submit,
// poll to terminal, fetch output 0.
type Backend struct {
	d            Dispatcher
	params       Params
	pollInterval time.Duration
}

// NewBackend constructs a Backend with default params.
func NewBackend(d Dispatcher) *Backend {
	return NewBackendWithParams(d, Params{})
}

// NewBackendWithParams constructs a Backend for one provider block.
func NewBackendWithParams(d Dispatcher, p Params) *Backend {
	return &Backend{d: d, params: p, pollInterval: 250 * time.Millisecond}
}

// WithPollInterval overrides the default poll interval (250ms).
func (b *Backend) WithPollInterval(d time.Duration) *Backend {
	if d > 0 {
		b.pollInterval = d
	}
	return b
}

// Type returns the provider type.
func (b *Backend) Type() string { return ProviderType }

// BuildRequest turns one entry plus a cell config into a dispatcher
// SubmitRequest. Returns an error wrapping backend.ErrSkip when the
// entry cannot be expressed in this provider's mode.
func (b *Backend) BuildRequest(e *entry.Entry, cfg backend.Config) (SubmitRequest, error) {
	req := SubmitRequest{
		Labels:          mergeLabels(e.Labels, b.params.Labels),
		DeadlineSeconds: b.params.DeadlineSeconds,
	}

	if len(b.params.Inputs) > 0 {
		inputs, used, err := ExpandTemplate(b.params.Inputs, e, cfg)
		if err != nil {
			return SubmitRequest{}, err
		}
		req.Workflow = b.params.Workflow
		req.Inputs = inputs
		for _, idx := range used {
			req.Files = append(req.Files, uploadFile(cfg.InputImages[idx], idx))
		}
		return req, nil
	}

	if e.Native == nil || e.Native.Workflow == "" {
		return SubmitRequest{}, fmt.Errorf("%w: entry has no native block to replay (set params.inputs to build requests from the prompt)", backend.ErrSkip)
	}
	req.Workflow = e.Native.Workflow
	if b.params.Workflow != "" {
		req.Workflow = b.params.Workflow
	}
	req.Inputs = deepCopyInputs(e.Native.Inputs)
	if cfg.Seed != nil {
		overrideSeeds(req.Inputs, b.params.seedFields(), *cfg.Seed)
	}

	// Native inputs may refer to uploaded files with the dispatcher's
	// {"$file": "<name>"} placeholder. Attach the entry's input images
	// those placeholders name.
	refs := fileRefs(req.Inputs)
	for _, name := range refs {
		found := false
		for _, img := range cfg.InputImages {
			if img.Filename == name {
				req.Files = append(req.Files, InputFile{Filename: img.Filename, ContentType: img.ContentType, Data: img.Bytes})
				found = true
				break
			}
		}
		if !found {
			return SubmitRequest{}, fmt.Errorf("%w: native inputs reference file %q but the entry has no such input image", backend.ErrSkip, name)
		}
	}
	return req, nil
}

// Generate submits one entry, polls to terminal, fetches output 0, and
// returns it as a backend.Output.
func (b *Backend) Generate(ctx context.Context, e *entry.Entry, cfg backend.Config) (*backend.Output, error) {
	req, err := b.BuildRequest(e, cfg)
	if err != nil {
		return nil, err
	}

	submittedAt := time.Now().UTC()
	ref, err := b.d.Submit(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("submit: %w", err)
	}

	job, err := b.pollToTerminal(ctx, ref.ID)
	if err != nil {
		return nil, fmt.Errorf("poll: %w", err)
	}
	completedAt := time.Now().UTC()

	if job.Status != StatusCompleted {
		if job.Error != nil {
			return nil, fmt.Errorf("job status %s: %w", job.Status, job.Error)
		}
		return nil, fmt.Errorf("job status %s", job.Status)
	}
	if len(job.Outputs) == 0 {
		return nil, ErrNoOutput
	}

	data, err := b.d.Fetch(ctx, ref.ID, 0)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}

	meta := map[string]any{
		"workflow":        job.Workflow,
		"workflow_sha256": job.WorkflowSHA256,
		"duration_ms":     completedAt.Sub(submittedAt).Milliseconds(),
	}
	if job.EffectiveSeed != nil {
		meta["effective_seed"] = *job.EffectiveSeed
	}
	if w, h, format, ok := imgutil.Info(data); ok {
		meta["width"], meta["height"], meta["format"] = w, h, format
	}

	h := sha256.Sum256(data)
	return &backend.Output{
		Bytes:         data,
		SHA256:        fmt.Sprintf("%x", h),
		Provider:      ProviderType,
		ProviderJobID: ref.ID,
		SubmittedAt:   submittedAt,
		CompletedAt:   completedAt,
		Metadata:      meta,
	}, nil
}

func (b *Backend) pollToTerminal(ctx context.Context, jobID string) (*Job, error) {
	for {
		job, err := b.d.Get(ctx, jobID)
		if err != nil {
			return nil, err
		}
		if job.Status.IsTerminal() {
			return job, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(b.pollInterval):
		}
	}
}

func mergeLabels(base, extra map[string]string) map[string]string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func deepCopyInputs(in map[string]map[string]any) map[string]map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]map[string]any, len(in))
	for node, fields := range in {
		cp := make(map[string]any, len(fields))
		for k, v := range fields {
			cp[k] = v
		}
		out[node] = cp
	}
	return out
}

func overrideSeeds(inputs map[string]map[string]any, fields []string, seed int64) {
	for _, nodeFields := range inputs {
		for _, f := range fields {
			if _, ok := nodeFields[f]; ok {
				nodeFields[f] = seed
			}
		}
	}
}

// fileRefs returns the sorted, de-duplicated names used in
// {"$file": "<name>"} placeholders anywhere in the inputs.
func fileRefs(inputs map[string]map[string]any) []string {
	var names []string
	seen := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if len(x) == 1 {
				if name, ok := x["$file"].(string); ok {
					if !seen[name] {
						seen[name] = true
						names = append(names, name)
					}
					return
				}
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	for _, fields := range inputs {
		for _, v := range fields {
			walk(v)
		}
	}
	sort.Strings(names)
	return names
}
