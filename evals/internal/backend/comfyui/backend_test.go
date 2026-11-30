// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

func ptr[T any](v T) *T { return &v }

func nativeEntry() *entry.Entry {
	return &entry.Entry{
		ID:     "e1",
		Prompt: "a red bicycle leaning on a brick wall",
		Seed:   ptr(int64(42)),
		Labels: map[string]string{"category": "still-life"},
		Native: &entry.Native{
			Workflow: "text-to-image",
			Inputs: map[string]map[string]any{
				"6": {"text": "a red bicycle leaning on a brick wall"},
				"3": {"seed": float64(42)},
			},
		},
	}
}

func TestNativeReplayAgainstFake(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	b := comfyui.NewBackend(fake)
	if b.Type() != comfyui.ProviderType {
		t.Fatalf("Type() = %q, want %q", b.Type(), comfyui.ProviderType)
	}

	out, err := b.Generate(context.Background(), nativeEntry(), backend.Config{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, _, format, ok := imgutil.Info(out.Bytes); !ok || format != "png" {
		t.Error("fake output should be a real PNG")
	}
	if out.SHA256 == "" || out.ProviderJobID == "" || out.Provider != comfyui.ProviderType {
		t.Errorf("output = %+v", out)
	}
	if out.Metadata["workflow"] != "text-to-image" {
		t.Errorf("metadata workflow = %v", out.Metadata["workflow"])
	}
	if out.Metadata["effective_seed"] != int64(42) {
		t.Errorf("metadata effective_seed = %v", out.Metadata["effective_seed"])
	}
	req := fake.Submitted[0]
	if req.Labels["category"] != "still-life" {
		t.Errorf("entry labels not forwarded: %v", req.Labels)
	}
}

func TestNativeReplaySeedOverrideDoesNotMutateEntry(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	b := comfyui.NewBackend(fake)
	e := nativeEntry()

	if _, err := b.Generate(context.Background(), e, backend.Config{Seed: ptr(int64(7))}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := fake.Submitted[0].Inputs["3"]["seed"]; got != int64(7) {
		t.Errorf("submitted seed = %v, want 7", got)
	}
	if got := e.Native.Inputs["3"]["seed"]; got != float64(42) {
		t.Errorf("entry seed mutated to %v", got)
	}
}

func TestNativeReplayWorkflowOverride(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	b := comfyui.NewBackendWithParams(fake, comfyui.Params{Workflow: "text-to-image-v2"})
	if _, err := b.Generate(context.Background(), nativeEntry(), backend.Config{}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if fake.Submitted[0].Workflow != "text-to-image-v2" {
		t.Errorf("workflow = %q", fake.Submitted[0].Workflow)
	}
}

func TestNativeReplaySkipsWithoutNative(t *testing.T) {
	b := comfyui.NewBackend(comfyui.NewFakeDispatcher())
	_, err := b.Generate(context.Background(), &entry.Entry{ID: "x", Prompt: "p"}, backend.Config{})
	if !errors.Is(err, backend.ErrSkip) {
		t.Fatalf("want ErrSkip, got %v", err)
	}
}

func TestNativeReplayAttachesFileRefs(t *testing.T) {
	fake := comfyui.NewFakeDispatcher()
	b := comfyui.NewBackend(fake)
	e := &entry.Entry{
		ID: "edit",
		Native: &entry.Native{
			Workflow: "image-edit",
			Inputs: map[string]map[string]any{
				"10": {"image": map[string]any{"$file": "house.png"}},
			},
		},
	}
	img := backend.InputImage{Bytes: []byte("png"), Filename: "house.png", ContentType: "image/png"}

	if _, err := b.Generate(context.Background(), e, backend.Config{InputImages: []backend.InputImage{img}}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	files := fake.Submitted[0].Files
	if len(files) != 1 || files[0].Filename != "house.png" {
		t.Errorf("files = %+v", files)
	}

	// The referenced image is missing: skip, do not fail.
	if _, err := b.Generate(context.Background(), e, backend.Config{}); !errors.Is(err, backend.ErrSkip) {
		t.Errorf("missing $file image: want ErrSkip, got %v", err)
	}
}

func templateParams() comfyui.Params {
	return comfyui.Params{
		Workflow: "text-to-image",
		Inputs: map[string]map[string]any{
			"6":  {"text": "{{prompt}}, soft light"},
			"7":  {"text": "{{negative_prompt}}"},
			"5":  {"width": "{{width}}", "height": "{{height}}"},
			"3":  {"seed": "{{seed}}", "steps": 20},
			"10": {"image": "{{input_image}}"},
		},
	}
}

func TestTemplateMode(t *testing.T) {
	p := templateParams()
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	fake := comfyui.NewFakeDispatcher()
	b := comfyui.NewBackendWithParams(fake, p)
	e := &entry.Entry{
		ID: "t1", Prompt: "a teapot", NegativePrompt: "blurry",
		Width: 1024, Height: 768, Seed: ptr(int64(5)),
	}
	img := backend.InputImage{Bytes: []byte("jpg"), Filename: "Sketch.JPG", ContentType: "image/jpeg"}

	if _, err := b.Generate(context.Background(), e, backend.Config{Seed: ptr(int64(9)), InputImages: []backend.InputImage{img}}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	req := fake.Submitted[0]
	if req.Workflow != "text-to-image" {
		t.Errorf("workflow = %q", req.Workflow)
	}
	checks := map[string]any{
		"6.text":   "a teapot, soft light",
		"7.text":   "blurry",
		"5.width":  1024,
		"5.height": 768,
		"3.seed":   int64(9), // sweep seed wins over the entry seed
		"3.steps":  20,
	}
	for path, want := range checks {
		node, field, _ := strings.Cut(path, ".")
		if got := req.Inputs[node][field]; got != want {
			t.Errorf("inputs[%s] = %#v, want %#v", path, got, want)
		}
	}
	ref, ok := req.Inputs["10"]["image"].(map[string]any)
	if !ok || ref["$file"] != "input-0.jpg" {
		t.Errorf("input image placeholder = %#v", req.Inputs["10"]["image"])
	}
	if len(req.Files) != 1 || req.Files[0].Filename != "input-0.jpg" {
		t.Errorf("files = %+v", req.Files)
	}
	// The template itself must stay untouched for the next cell.
	if p.Inputs["6"]["text"] != "{{prompt}}, soft light" {
		t.Error("template mutated")
	}
}

func TestTemplateSkips(t *testing.T) {
	b := comfyui.NewBackendWithParams(comfyui.NewFakeDispatcher(), templateParams())
	full := entry.Entry{ID: "t", Prompt: "p", Width: 8, Height: 8, Seed: ptr(int64(1))}
	img := []backend.InputImage{{Bytes: []byte("x"), Filename: "a.png"}}

	cases := map[string]struct {
		mutate func(e *entry.Entry)
		images []backend.InputImage
	}{
		"no prompt":      {func(e *entry.Entry) { e.Prompt = "" }, img},
		"no width":       {func(e *entry.Entry) { e.Width = 0 }, img},
		"no seed":        {func(e *entry.Entry) { e.Seed = nil }, img},
		"no input image": {func(e *entry.Entry) {}, nil},
	}
	for name, tc := range cases {
		e := full
		tc.mutate(&e)
		_, err := b.Generate(context.Background(), &e, backend.Config{InputImages: tc.images})
		if !errors.Is(err, backend.ErrSkip) {
			t.Errorf("%s: want ErrSkip, got %v", name, err)
		}
	}
}

func TestParamsValidate(t *testing.T) {
	bad := []comfyui.Params{
		{Inputs: map[string]map[string]any{"1": {"text": "{{prompt}}"}}},                      // no workflow
		{Workflow: "w", Inputs: map[string]map[string]any{"1": {"text": "{{promt}}"}}},        // typo
		{Workflow: "w", Inputs: map[string]map[string]any{"1": {"x": "see {{input_image}}"}}}, // embedded image
		{DeadlineSeconds: -1},
	}
	for i, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("case %d: expected a validation error", i)
		}
	}
	if err := (comfyui.Params{}).Validate(); err != nil {
		t.Errorf("empty params (native mode) should validate: %v", err)
	}
}
