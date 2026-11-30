// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package openai_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/openai"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

func ptr[T any](v T) *T { return &v }

var png8 = imgutil.Solid(color.RGBA{20, 120, 200, 255}, 8, 8)

func TestGenerationsB64(t *testing.T) {
	var body map[string]any
	var authz string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			t.Errorf("path = %s", r.URL.Path)
		}
		authz = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("X-Request-Id", "req-1")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(png8), "revised_prompt": "rp"}},
		})
	}))
	defer srv.Close()

	b := openai.NewBackend(openai.NewClient(srv.URL, "k", time.Second), openai.Params{
		Model:     "image-model",
		Quality:   "high",
		SeedParam: "seed",
		ExtraBody: map[string]any{"style": "natural", "extra_body": map[string]any{"steps": 20}},
	})
	e := &entry.Entry{ID: "e", Prompt: "a red bicycle leaning on a brick wall", Width: 1024, Height: 768, Seed: ptr(int64(3))}
	out, err := b.Generate(context.Background(), e, backend.Config{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if string(out.Bytes) != string(png8) || out.ProviderJobID != "req-1" {
		t.Errorf("output = %d bytes, job %q", len(out.Bytes), out.ProviderJobID)
	}
	if authz != "Bearer k" {
		t.Errorf("Authorization = %q", authz)
	}
	want := map[string]any{
		"model": "image-model", "prompt": e.Prompt, "size": "1024x768",
		"quality": "high", "seed": float64(3), "style": "natural", "n": float64(1),
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("body[%s] = %#v, want %#v", k, body[k], v)
		}
	}
	if nested, ok := body["extra_body"].(map[string]any); !ok || nested["steps"] != float64(20) {
		t.Errorf("nested extra_body = %#v", body["extra_body"])
	}
	if _, ok := body["response_format"]; ok {
		t.Error("response_format should be omitted unless configured")
	}
	if out.Metadata["revised_prompt"] != "rp" || out.Metadata["width"] != 8 {
		t.Errorf("metadata = %v", out.Metadata)
	}
}

func TestEditsMultipartAndRelativeURL(t *testing.T) {
	var fields map[string]string
	var gotImage, gotType, fetchAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/images/edits", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("multipart: %v", err)
		}
		fields = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			fields[k] = v[0]
		}
		f, fh, err := r.FormFile("image")
		if err != nil {
			t.Fatalf("image part: %v", err)
		}
		b, _ := io.ReadAll(f)
		gotImage, gotType = string(b), fh.Header.Get("Content-Type")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"url": "/outputs/abc.png"}}})
	})
	mux.HandleFunc("GET /outputs/abc.png", func(w http.ResponseWriter, r *http.Request) {
		fetchAuth = r.Header.Get("Authorization")
		_, _ = w.Write(png8)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	b := openai.NewBackend(openai.NewClient(srv.URL+"/v1/", "k", time.Second), openai.Params{
		Model:     "image-edit",
		Size:      "512x512",
		ExtraBody: map[string]any{"extra_body": map[string]any{"denoise": 0.6}},
	})
	cfg := backend.Config{InputImages: []backend.InputImage{{Bytes: []byte("sketch"), Filename: "sketch.png", ContentType: "image/png"}}}
	out, err := b.Generate(context.Background(), &entry.Entry{ID: "e", Prompt: "a teapot"}, cfg)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if string(out.Bytes) != string(png8) {
		t.Error("fetched bytes mismatch")
	}
	if out.Metadata["endpoint"] != "edits" {
		t.Errorf("endpoint = %v", out.Metadata["endpoint"])
	}
	if fields["model"] != "image-edit" || fields["prompt"] != "a teapot" || fields["size"] != "512x512" {
		t.Errorf("fields = %v", fields)
	}
	if fields["extra_body"] != `{"denoise":0.6}` {
		t.Errorf("extra_body field = %q", fields["extra_body"])
	}
	if gotImage != "sketch" || gotType != "image/png" {
		t.Errorf("image part = %q (%s)", gotImage, gotType)
	}
	if fetchAuth != "Bearer k" {
		t.Errorf("same-host fetch should carry the key, got %q", fetchAuth)
	}
}

func TestErrorMessageSurfaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"model not found: nope"}}`)
	}))
	defer srv.Close()
	b := openai.NewBackend(openai.NewClient(srv.URL, "", time.Second), openai.Params{Model: "nope"})
	_, err := b.Generate(context.Background(), &entry.Entry{ID: "e", Prompt: "p"}, backend.Config{})
	if err == nil || !strings.Contains(err.Error(), "model not found: nope") {
		t.Errorf("err = %v", err)
	}
}

func TestSkipWithoutPromptAndSizeRules(t *testing.T) {
	fake := openai.NewFake()
	b := openai.NewBackend(fake, openai.Params{Model: "m"})
	if _, err := b.Generate(context.Background(), &entry.Entry{ID: "e"}, backend.Config{}); !errors.Is(err, backend.ErrSkip) {
		t.Errorf("want ErrSkip, got %v", err)
	}

	// size auto with no entry size: omitted.
	if _, err := b.Generate(context.Background(), &entry.Entry{ID: "e", Prompt: "p"}, backend.Config{}); err != nil {
		t.Fatal(err)
	}
	if got := fake.Requests()[0].Size; got != "" {
		t.Errorf("auto size without entry dims = %q, want empty", got)
	}

	// sweep seed overrides entry seed.
	_, _ = b.Generate(context.Background(), &entry.Entry{ID: "e", Prompt: "p", Width: 64, Height: 32, Seed: ptr(int64(1))}, backend.Config{Seed: ptr(int64(2))})
	req := fake.Requests()[1]
	if req.Size != "64x32" || req.Seed == nil || *req.Seed != 2 {
		t.Errorf("request = %+v", req)
	}
}

func TestFakeDeterministic(t *testing.T) {
	f := openai.NewFake()
	req := openai.Request{Model: "m", Prompt: "p", Size: "64x32"}
	a, _ := f.Generate(context.Background(), req)
	b, _ := f.Generate(context.Background(), req)
	if string(a.Bytes) != string(b.Bytes) {
		t.Error("fake should be deterministic")
	}
	if w, h, _, _ := imgutil.Info(a.Bytes); w != 64 || h != 32 {
		t.Errorf("fake dims = %dx%d, want 64x32", w, h)
	}
	req.Prompt = "q"
	c, _ := f.Generate(context.Background(), req)
	if string(a.Bytes) == string(c.Bytes) {
		t.Error("different prompts should give different images")
	}
}

func TestParamsValidate(t *testing.T) {
	if err := (openai.Params{}).Validate(); err == nil {
		t.Error("model is required")
	}
	if err := (openai.Params{Model: "m", ExtraBody: map[string]any{"prompt": "x"}}).Validate(); err == nil {
		t.Error("extra_body must not override prompt")
	}
	if err := (openai.Params{Model: "m"}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestDottedParamsDoNotMutateParams(t *testing.T) {
	extra := map[string]any{"extra_body": map[string]any{"steps": 20}}
	req := openai.Request{
		Model: "m", Prompt: "p", Extra: extra,
		Seed: ptr(int64(5)), SeedParam: "extra_body.seed",
		NegativePrompt: "blurry", NegativePromptParam: "extra_body.negative_prompt",
	}
	body := req.Body()
	nested, ok := body["extra_body"].(map[string]any)
	if !ok || nested["seed"] != int64(5) || nested["negative_prompt"] != "blurry" || nested["steps"] != 20 {
		t.Errorf("extra_body = %#v", body["extra_body"])
	}
	if _, leaked := extra["extra_body"].(map[string]any)["seed"]; leaked {
		t.Error("Body must not mutate the params' nested maps")
	}
	if err := (openai.Params{Model: "m", SeedParam: "extra_body..seed"}).Validate(); err == nil {
		t.Error("empty path segment should be rejected")
	}
	if err := (openai.Params{Model: "m", NegativePromptParam: "prompt"}).Validate(); err == nil {
		t.Error("negative_prompt_param must not overwrite the prompt")
	}
}
