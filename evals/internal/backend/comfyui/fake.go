// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

// FakeDispatcher returns canned outputs for tests and dry runs. Each
// submitted job completes immediately; no network is involved.
type FakeDispatcher struct {
	mu      sync.Mutex
	jobs    map[string]*Job
	outputs map[string][]byte // jobID:index -> bytes
	counter int
	latency time.Duration

	// Submitted records every request in order, for test assertions.
	Submitted []SubmitRequest

	// OutputFunc generates output bytes for a request. If nil, a small
	// deterministic placeholder PNG is derived from the workflow, the
	// inputs and the uploaded files.
	OutputFunc func(req SubmitRequest) []byte
}

// NewFakeDispatcher creates a fake dispatcher.
func NewFakeDispatcher() *FakeDispatcher {
	return &FakeDispatcher{
		jobs:    make(map[string]*Job),
		outputs: make(map[string][]byte),
	}
}

// WithLatency adds simulated processing delay to recorded timestamps.
func (f *FakeDispatcher) WithLatency(d time.Duration) *FakeDispatcher {
	f.latency = d
	return f
}

// WithOutputFunc sets a custom output generator.
func (f *FakeDispatcher) WithOutputFunc(fn func(SubmitRequest) []byte) *FakeDispatcher {
	f.OutputFunc = fn
	return f
}

func (f *FakeDispatcher) Submit(_ context.Context, req SubmitRequest) (JobRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.counter++
	id := fmt.Sprintf("fake-%04d", f.counter)
	now := time.Now().UTC()
	f.Submitted = append(f.Submitted, req)

	output := f.generateOutput(req)

	job := &Job{
		ID:             id,
		Workflow:       req.Workflow,
		Status:         StatusCompleted,
		Labels:         req.Labels,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      now,
		StartedAt:      now,
		CompletedAt:    now.Add(f.latency),
		EffectiveSeed:  extractSeed(req.Inputs),
		WorkflowSHA256: "fake-sha256",
		Inputs:         req.Inputs,
		Outputs: []JobOutput{
			{Index: 0, Kind: "image", Format: "png", Bytes: int64(len(output))},
		},
	}

	f.jobs[id] = job
	f.outputs[fmt.Sprintf("%s:0", id)] = output

	return JobRef{
		ID:       id,
		Status:   StatusCompleted,
		Deadline: now.Add(5 * time.Minute),
	}, nil
}

func (f *FakeDispatcher) Get(_ context.Context, id string) (*Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	job, ok := f.jobs[id]
	if !ok {
		return nil, fmt.Errorf("job not found: %s", id)
	}
	return job, nil
}

func (f *FakeDispatcher) Fetch(_ context.Context, id string, outputIndex int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	key := fmt.Sprintf("%s:%d", id, outputIndex)
	data, ok := f.outputs[key]
	if !ok {
		return nil, fmt.Errorf("output not found: %s", key)
	}
	return data, nil
}

func (f *FakeDispatcher) Cancel(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	job, ok := f.jobs[id]
	if !ok {
		return fmt.Errorf("job not found: %s", id)
	}
	if job.Status.IsTerminal() {
		return fmt.Errorf("job %s is already in terminal state: %s", id, job.Status)
	}
	job.Status = StatusCancelled
	return nil
}

func (f *FakeDispatcher) generateOutput(req SubmitRequest) []byte {
	if f.OutputFunc != nil {
		return f.OutputFunc(req)
	}
	// encoding/json sorts map keys, so this key is deterministic.
	inputs, _ := json.Marshal(req.Inputs)
	key := fmt.Sprintf("comfyui-jobs:%s:%s:%d", req.Workflow, inputs, len(req.Files))
	w, h := extractInt(req.Inputs, "width"), extractInt(req.Inputs, "height")
	return imgutil.Placeholder(key, w, h)
}

func extractSeed(inputs map[string]map[string]any) *int64 {
	for _, fields := range inputs {
		for _, name := range []string{"seed", "noise_seed"} {
			if v, ok := fields[name]; ok {
				if i, ok := toInt64(v); ok {
					return &i
				}
			}
		}
	}
	return nil
}

func extractInt(inputs map[string]map[string]any, field string) int {
	for _, fields := range inputs {
		if v, ok := fields[field]; ok {
			if i, ok := toInt64(v); ok {
				return int(i)
			}
		}
	}
	return 0
}

func toInt64(v any) (int64, bool) {
	switch s := v.(type) {
	case float64:
		return int64(s), true
	case int64:
		return s, true
	case int:
		return int64(s), true
	}
	return 0, false
}
