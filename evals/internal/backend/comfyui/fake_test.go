// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/comfyui"
)

func TestFakeDispatcherSubmitAndGet(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	ctx := context.Background()

	ref, err := fake.Submit(ctx, comfyui.SubmitRequest{
		Workflow: "text-to-image",
		Inputs: map[string]map[string]any{
			"6": {"text": "test prompt"},
			"3": {"seed": float64(42)},
		},
		Labels: map[string]string{"test": "true"},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if ref.ID == "" || ref.Status != comfyui.StatusCompleted {
		t.Fatalf("ref = %+v", ref)
	}

	job, err := fake.Get(ctx, ref.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if job.Workflow != "text-to-image" {
		t.Errorf("workflow = %s", job.Workflow)
	}
	if job.EffectiveSeed == nil || *job.EffectiveSeed != 42 {
		t.Errorf("seed = %v, want 42", job.EffectiveSeed)
	}
	if len(job.Outputs) != 1 {
		t.Fatalf("outputs = %d, want 1", len(job.Outputs))
	}
}

func TestFakeDispatcherFetch(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	ctx := context.Background()

	ref, _ := fake.Submit(ctx, comfyui.SubmitRequest{
		Workflow: "text-to-image",
		Inputs:   map[string]map[string]any{"6": {"text": "test"}},
	})
	data, err := fake.Fetch(ctx, ref.ID, 0)
	if err != nil || len(data) == 0 {
		t.Fatalf("Fetch = %d bytes, %v", len(data), err)
	}
	if _, err := fake.Fetch(ctx, ref.ID, 99); err == nil {
		t.Fatal("expected error for invalid output index")
	}
}

func TestFakeDispatcherCancelCompleted(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	ref, _ := fake.Submit(context.Background(), comfyui.SubmitRequest{Workflow: "text-to-image"})
	if err := fake.Cancel(context.Background(), ref.ID); err == nil {
		t.Fatal("expected error cancelling a completed job")
	}
}

func TestFakeDispatcherDeterministicOutput(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	ctx := context.Background()
	req := comfyui.SubmitRequest{
		Workflow: "text-to-image",
		Inputs:   map[string]map[string]any{"3": {"seed": float64(42)}},
	}
	ref1, _ := fake.Submit(ctx, req)
	ref2, _ := fake.Submit(ctx, req)
	data1, _ := fake.Fetch(ctx, ref1.ID, 0)
	data2, _ := fake.Fetch(ctx, ref2.ID, 0)
	if !bytes.Equal(data1, data2) {
		t.Error("expected deterministic output for the same request")
	}

	other, _ := fake.Submit(ctx, comfyui.SubmitRequest{Workflow: "text-to-image-v2", Inputs: req.Inputs})
	data3, _ := fake.Fetch(ctx, other.ID, 0)
	if bytes.Equal(data1, data3) {
		t.Error("expected different output for a different workflow")
	}
}

func TestFakeDispatcherCustomOutput(t *testing.T) {
	fake := comfyui.NewFakeDispatcher().
		WithOutputFunc(func(req comfyui.SubmitRequest) []byte {
			return []byte("custom-output-" + req.Workflow)
		})
	ref, _ := fake.Submit(context.Background(), comfyui.SubmitRequest{Workflow: "text-to-image"})
	data, _ := fake.Fetch(context.Background(), ref.ID, 0)
	if string(data) != "custom-output-text-to-image" {
		t.Errorf("output = %q", data)
	}
}
