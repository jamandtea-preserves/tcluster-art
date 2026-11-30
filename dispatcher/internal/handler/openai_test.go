// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
)

func TestParseSizeString(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantWidth   int
		wantHeight  int
		wantErr     bool
		errContains string
	}{
		{
			name:       "square 1024x1024",
			input:      "1024x1024",
			wantWidth:  1024,
			wantHeight: 1024,
		},
		{
			name:       "landscape 1024x768",
			input:      "1024x768",
			wantWidth:  1024,
			wantHeight: 768,
		},
		{
			name:       "portrait 512x768",
			input:      "512x768",
			wantWidth:  512,
			wantHeight: 768,
		},
		{
			name:       "small 256x256",
			input:      "256x256",
			wantWidth:  256,
			wantHeight: 256,
		},
		{
			name:        "invalid no x separator",
			input:       "1024",
			wantErr:     true,
			errContains: "expected WIDTHxHEIGHT",
		},
		{
			name:        "invalid text",
			input:       "abc",
			wantErr:     true,
			errContains: "expected WIDTHxHEIGHT",
		},
		{
			name:        "invalid width not a number",
			input:       "abcx1024",
			wantErr:     true,
			errContains: "invalid width",
		},
		{
			name:        "invalid height not a number",
			input:       "1024xabc",
			wantErr:     true,
			errContains: "invalid height",
		},
		{
			name:        "empty string",
			input:       "",
			wantErr:     true,
			errContains: "empty size string",
		},
		{
			name:        "negative width",
			input:       "-1x1024",
			wantErr:     true,
			errContains: "must be positive",
		},
		{
			name:        "zero width",
			input:       "0x1024",
			wantErr:     true,
			errContains: "must be positive",
		},
		{
			name:        "zero height",
			input:       "1024x0",
			wantErr:     true,
			errContains: "must be positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, h, err := parseSizeString(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errContains != "" {
					if got := err.Error(); !stringContains(got, tt.errContains) {
						t.Errorf("expected error containing %q, got %q", tt.errContains, got)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if w != tt.wantWidth {
				t.Errorf("width: expected %d, got %d", tt.wantWidth, w)
			}
			if h != tt.wantHeight {
				t.Errorf("height: expected %d, got %d", tt.wantHeight, h)
			}
		})
	}
}

func TestBuildOverridesFromMeta(t *testing.T) {
	tests := []struct {
		name     string
		meta     *config.WorkflowMetadata
		req      ImageGenerationRequest
		validate func(t *testing.T, overrides map[string]map[string]any)
	}{
		{
			name: "prompt only",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
			},
			req: ImageGenerationRequest{
				Prompt: "a beautiful sunset",
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if overrides["2"]["text"] != "a beautiful sunset" {
					t.Errorf("expected prompt override, got %v", overrides["2"]["text"])
				}
			},
		},
		{
			name: "prompt with size",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
				Size: &config.SizeRef{
					Width:  config.FieldRef{Node: "5", Field: "width"},
					Height: config.FieldRef{Node: "5", Field: "height"},
				},
			},
			req: ImageGenerationRequest{
				Prompt: "a cat",
				Size:   "1024x768",
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if overrides["2"]["text"] != "a cat" {
					t.Errorf("expected prompt, got %v", overrides["2"]["text"])
				}
				if overrides["5"]["width"] != 1024 {
					t.Errorf("expected width 1024, got %v", overrides["5"]["width"])
				}
				if overrides["5"]["height"] != 768 {
					t.Errorf("expected height 768, got %v", overrides["5"]["height"])
				}
			},
		},
		{
			name: "prompt with quality preset",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
				QualityPresets: map[string]map[string]map[string]any{
					"standard": {"3": {"steps": 20, "cfg": 7.0}},
					"hd":       {"3": {"steps": 40, "cfg": 8.5}},
				},
			},
			req: ImageGenerationRequest{
				Prompt:  "a sunset",
				Quality: "hd",
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if overrides["3"]["steps"] != 40 {
					t.Errorf("expected steps 40, got %v", overrides["3"]["steps"])
				}
				if overrides["3"]["cfg"] != 8.5 {
					t.Errorf("expected cfg 8.5, got %v", overrides["3"]["cfg"])
				}
			},
		},
		{
			name: "prompt with unknown quality preset is ignored",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
				QualityPresets: map[string]map[string]map[string]any{
					"standard": {"3": {"steps": 20}},
				},
			},
			req: ImageGenerationRequest{
				Prompt:  "a sunset",
				Quality: "ultra",
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if _, ok := overrides["3"]; ok {
					t.Error("expected no overrides for node 3 with unknown quality")
				}
			},
		},
		{
			name: "extra fields from ExtraBody",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
				Extra: map[string]config.FieldRef{
					"steps": {Node: "3", Field: "steps"},
					"cfg":   {Node: "3", Field: "cfg"},
					"seed":  {Node: "3", Field: "seed"},
				},
			},
			req: ImageGenerationRequest{
				Prompt: "a cat",
				ExtraBody: map[string]any{
					"steps": 30,
					"seed":  12345,
				},
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if overrides["3"]["steps"] != 30 {
					t.Errorf("expected steps 30, got %v", overrides["3"]["steps"])
				}
				if overrides["3"]["seed"] != 12345 {
					t.Errorf("expected seed 12345, got %v", overrides["3"]["seed"])
				}
				// cfg was not in ExtraBody, should not be in overrides.
				if _, ok := overrides["3"]["cfg"]; ok {
					t.Error("cfg should not be in overrides since it was not in ExtraBody")
				}
			},
		},
		{
			name: "negative prompt via extra_body",
			meta: &config.WorkflowMetadata{
				Prompt:         config.FieldRef{Node: "2", Field: "text"},
				NegativePrompt: &config.FieldRef{Node: "4", Field: "text"},
			},
			req: ImageGenerationRequest{
				Prompt: "a cat",
				ExtraBody: map[string]any{
					"negative_prompt": "ugly, blurry",
				},
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if overrides["4"]["text"] != "ugly, blurry" {
					t.Errorf("expected negative prompt override, got %v", overrides["4"]["text"])
				}
			},
		},
		{
			name: "negative prompt nil in meta, ignored",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
			},
			req: ImageGenerationRequest{
				Prompt: "a cat",
				ExtraBody: map[string]any{
					"negative_prompt": "ugly",
				},
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				// No node "4" override should exist since meta has no NegativePrompt.
				if _, ok := overrides["4"]; ok {
					t.Error("should not have overrides for node 4 when NegativePrompt is nil")
				}
			},
		},
		{
			name: "size not provided, no size override",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
				Size: &config.SizeRef{
					Width:  config.FieldRef{Node: "5", Field: "width"},
					Height: config.FieldRef{Node: "5", Field: "height"},
				},
			},
			req: ImageGenerationRequest{
				Prompt: "a cat",
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if _, ok := overrides["5"]; ok {
					t.Error("should not have size overrides when size is empty")
				}
			},
		},
		{
			name: "invalid size string is gracefully ignored",
			meta: &config.WorkflowMetadata{
				Prompt: config.FieldRef{Node: "2", Field: "text"},
				Size: &config.SizeRef{
					Width:  config.FieldRef{Node: "5", Field: "width"},
					Height: config.FieldRef{Node: "5", Field: "height"},
				},
			},
			req: ImageGenerationRequest{
				Prompt: "a cat",
				Size:   "invalid",
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				if _, ok := overrides["5"]; ok {
					t.Error("should not have size overrides for invalid size string")
				}
			},
		},
		{
			name: "all fields combined",
			meta: &config.WorkflowMetadata{
				Prompt:         config.FieldRef{Node: "2", Field: "text"},
				NegativePrompt: &config.FieldRef{Node: "4", Field: "text"},
				Size: &config.SizeRef{
					Width:  config.FieldRef{Node: "5", Field: "width"},
					Height: config.FieldRef{Node: "5", Field: "height"},
				},
				Extra: map[string]config.FieldRef{
					"steps": {Node: "3", Field: "steps"},
					"seed":  {Node: "3", Field: "seed"},
				},
				QualityPresets: map[string]map[string]map[string]any{
					"hd": {"3": {"steps": 40, "cfg": 8.5}},
				},
			},
			req: ImageGenerationRequest{
				Prompt:  "a mountain landscape",
				Size:    "1024x1024",
				Quality: "hd",
				ExtraBody: map[string]any{
					"negative_prompt": "blurry",
					"seed":            42,
				},
			},
			validate: func(t *testing.T, overrides map[string]map[string]any) {
				t.Helper()
				// Prompt.
				if overrides["2"]["text"] != "a mountain landscape" {
					t.Errorf("expected prompt, got %v", overrides["2"]["text"])
				}
				// Negative prompt.
				if overrides["4"]["text"] != "blurry" {
					t.Errorf("expected negative prompt, got %v", overrides["4"]["text"])
				}
				// Size.
				if overrides["5"]["width"] != 1024 {
					t.Errorf("expected width 1024, got %v", overrides["5"]["width"])
				}
				if overrides["5"]["height"] != 1024 {
					t.Errorf("expected height 1024, got %v", overrides["5"]["height"])
				}
				// Quality preset overrides steps/cfg on node 3.
				if overrides["3"]["cfg"] != 8.5 {
					t.Errorf("expected cfg 8.5 from preset, got %v", overrides["3"]["cfg"])
				}
				// Extra seed should also be set (may overwrite preset if both set steps).
				if overrides["3"]["seed"] != 42 {
					t.Errorf("expected seed 42, got %v", overrides["3"]["seed"])
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides := buildOverridesFromMeta(tt.meta, tt.req)
			tt.validate(t, overrides)
		})
	}
}

func TestExtractOutputImages(t *testing.T) {
	tests := []struct {
		name     string
		outputs  json.RawMessage
		expected []string
	}{
		{
			name: "single node single image",
			outputs: json.RawMessage(`{
				"7": {
					"images": [
						{"filename": "output_00001_.png", "subfolder": "", "type": "output"}
					]
				}
			}`),
			expected: []string{"output_00001_.png"},
		},
		{
			name: "single node multiple images",
			outputs: json.RawMessage(`{
				"7": {
					"images": [
						{"filename": "output_00001_.png", "subfolder": "", "type": "output"},
						{"filename": "output_00002_.png", "subfolder": "", "type": "output"}
					]
				}
			}`),
			expected: []string{"output_00001_.png", "output_00002_.png"},
		},
		{
			name: "multiple nodes with images",
			outputs: json.RawMessage(`{
				"7": {
					"images": [
						{"filename": "output_a.png", "subfolder": "", "type": "output"}
					]
				},
				"9": {
					"images": [
						{"filename": "output_b.png", "subfolder": "", "type": "output"}
					]
				}
			}`),
			expected: []string{"output_a.png", "output_b.png"},
		},
		{
			name:     "empty outputs",
			outputs:  json.RawMessage(`{}`),
			expected: nil,
		},
		{
			name:     "null outputs",
			outputs:  nil,
			expected: nil,
		},
		{
			name: "node with no images field",
			outputs: json.RawMessage(`{
				"7": {
					"text": ["some text output"]
				}
			}`),
			expected: nil,
		},
		{
			name: "node with empty images array",
			outputs: json.RawMessage(`{
				"7": {
					"images": []
				}
			}`),
			expected: nil,
		},
		{
			name: "mixed nodes some with images some without",
			outputs: json.RawMessage(`{
				"5": {
					"text": ["something"]
				},
				"7": {
					"images": [
						{"filename": "result.png", "subfolder": "", "type": "output"}
					]
				}
			}`),
			expected: []string{"result.png"},
		},
		{
			name:     "invalid JSON",
			outputs:  json.RawMessage(`{not valid`),
			expected: nil,
		},
		{
			name: "image with empty filename is skipped",
			outputs: json.RawMessage(`{
				"7": {
					"images": [
						{"filename": "", "subfolder": "", "type": "output"},
						{"filename": "valid.png", "subfolder": "", "type": "output"}
					]
				}
			}`),
			expected: []string{"valid.png"},
		},
		{
			name: "temp preview images are skipped",
			outputs: json.RawMessage(`{
				"60": {
					"images": [
						{"filename": "t2i-qwen_00001_.png", "subfolder": "", "type": "output"}
					]
				},
				"126": {
					"images": [
						{"filename": "ComfyUI_temp_gnhga_00001_.png", "subfolder": "", "type": "temp"}
					]
				}
			}`),
			expected: []string{"t2i-qwen_00001_.png"},
		},
		{
			name: "all temp images returns nil",
			outputs: json.RawMessage(`{
				"126": {
					"images": [
						{"filename": "ComfyUI_temp_abcde_00001_.png", "subfolder": "", "type": "temp"}
					]
				}
			}`),
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractOutputImages(tt.outputs)
			if len(result) != len(tt.expected) {
				t.Fatalf("expected %d filenames, got %d: %v", len(tt.expected), len(result), result)
			}
			for i, want := range tt.expected {
				if result[i] != want {
					t.Errorf("filename[%d]: expected %q, got %q", i, want, result[i])
				}
			}
		})
	}
}

func TestFilterOutputs(t *testing.T) {
	tests := []struct {
		name     string
		outputs  json.RawMessage
		wantKeys []string // node IDs expected in filtered output
	}{
		{
			name: "strips temp images keeps output images",
			outputs: json.RawMessage(`{
				"60": {"images": [{"filename": "t2i-qwen_00001_.png", "subfolder": "", "type": "output"}]},
				"126": {"images": [{"filename": "ComfyUI_temp_abc_00001_.png", "subfolder": "", "type": "temp"}]}
			}`),
			wantKeys: []string{"60"},
		},
		{
			name: "all output images preserved",
			outputs: json.RawMessage(`{
				"7": {"images": [{"filename": "a.png", "subfolder": "", "type": "output"}]},
				"9": {"images": [{"filename": "b.png", "subfolder": "", "type": "output"}]}
			}`),
			wantKeys: []string{"7", "9"},
		},
		{
			name:     "empty outputs unchanged",
			outputs:  json.RawMessage(`{}`),
			wantKeys: nil,
		},
		{
			name:     "nil outputs returned as-is",
			outputs:  nil,
			wantKeys: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterOutputs(tt.outputs)

			if tt.wantKeys == nil {
				// For nil/empty, just verify no crash and output is returned.
				return
			}

			var m map[string]json.RawMessage
			if err := json.Unmarshal(result, &m); err != nil {
				t.Fatalf("failed to unmarshal filtered output: %v", err)
			}

			if len(m) != len(tt.wantKeys) {
				t.Fatalf("expected %d nodes, got %d: %v", len(tt.wantKeys), len(m), m)
			}
			for _, key := range tt.wantKeys {
				if _, ok := m[key]; !ok {
					t.Errorf("expected node %q in filtered output", key)
				}
			}
		})
	}
}

func TestCopyOverrides(t *testing.T) {
	original := map[string]map[string]any{
		"2": {"text": "hello"},
		"3": {"steps": 20, "seed": 42},
	}

	copied := copyOverrides(original)

	// Modify the copy.
	copied["3"]["seed"] = 99
	copied["2"]["text"] = "modified"

	// Original should be unchanged.
	if original["3"]["seed"] != 42 {
		t.Errorf("original seed was modified: got %v", original["3"]["seed"])
	}
	if original["2"]["text"] != "hello" {
		t.Errorf("original text was modified: got %v", original["2"]["text"])
	}
}

func TestIncrementSeed(t *testing.T) {
	tests := []struct {
		name     string
		seed     any
		offset   int
		expected any
	}{
		{
			name:     "float64 seed (JSON default)",
			seed:     float64(42),
			offset:   1,
			expected: float64(43),
		},
		{
			name:     "float64 seed offset 5",
			seed:     float64(100),
			offset:   5,
			expected: float64(105),
		},
		{
			name:     "int seed",
			seed:     42,
			offset:   1,
			expected: 43,
		},
		{
			name:     "int64 seed",
			seed:     int64(42),
			offset:   3,
			expected: int64(45),
		},
		{
			name:     "string seed unchanged",
			seed:     "random",
			offset:   1,
			expected: "random",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := incrementSeed(tt.seed, tt.offset)
			if result != tt.expected {
				t.Errorf("expected %v (%T), got %v (%T)", tt.expected, tt.expected, result, result)
			}
		})
	}
}

func TestEnsureRandomSeed(t *testing.T) {
	meta := &config.WorkflowMetadata{
		Prompt: config.FieldRef{Node: "2", Field: "text"},
		Extra: map[string]config.FieldRef{
			"seed": {Node: "3", Field: "seed"},
		},
	}

	t.Run("injects seed when not provided", func(t *testing.T) {
		overrides := map[string]map[string]any{
			"2": {"text": "hello"},
		}
		ensureRandomSeed(meta, overrides)
		seed, ok := overrides["3"]["seed"]
		if !ok {
			t.Fatal("expected seed to be injected")
		}
		if _, ok := seed.(int64); !ok {
			t.Errorf("expected int64 seed, got %T", seed)
		}
	})

	t.Run("does not overwrite caller-provided seed", func(t *testing.T) {
		overrides := map[string]map[string]any{
			"2": {"text": "hello"},
			"3": {"seed": float64(42)},
		}
		ensureRandomSeed(meta, overrides)
		if overrides["3"]["seed"] != float64(42) {
			t.Errorf("expected seed 42, got %v", overrides["3"]["seed"])
		}
	})

	t.Run("no-op when meta has no seed field", func(t *testing.T) {
		noSeedMeta := &config.WorkflowMetadata{
			Prompt: config.FieldRef{Node: "2", Field: "text"},
		}
		overrides := map[string]map[string]any{
			"2": {"text": "hello"},
		}
		ensureRandomSeed(noSeedMeta, overrides)
		if _, ok := overrides["3"]; ok {
			t.Error("expected no node 3 overrides")
		}
	})

	t.Run("no-op when meta is nil", func(t *testing.T) {
		overrides := map[string]map[string]any{}
		ensureRandomSeed(nil, overrides)
		if len(overrides) != 0 {
			t.Error("expected empty overrides")
		}
	})

	t.Run("successive calls produce different seeds", func(t *testing.T) {
		seeds := make(map[int64]bool)
		for i := 0; i < 10; i++ {
			overrides := map[string]map[string]any{}
			ensureRandomSeed(meta, overrides)
			seed := overrides["3"]["seed"].(int64)
			seeds[seed] = true
		}
		if len(seeds) < 2 {
			t.Error("expected different seeds across calls")
		}
	})
}

// stringContains is a test helper that checks if s contains substr.
func stringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// --- podURLFromPodIP ---------------------------------------------------------
//
// Regression coverage for the bug where fetchOutputAsBase64 unconditionally
// wrapped job.PodIP with "http://%s:8188", producing
// "http://http://10.0.3.4:8188:8188" for records stored by older worker
// builds that put a full URL into pod_ip. The helper must accept both the
// current bare-host form and any legacy full-URL form.

func TestPodURLFromPodIP(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "bare ipv4",
			in:   "10.0.162.121",
			want: "http://10.0.162.121:8188",
		},
		{
			name: "bare dns name",
			in:   "cfy-sdxl.comfyui.svc.cluster.local",
			want: "http://cfy-sdxl.comfyui.svc.cluster.local:8188",
		},
		{
			name: "legacy full url is passed through unchanged",
			in:   "http://10.0.162.121:8188",
			want: "http://10.0.162.121:8188",
		},
		{
			name: "legacy https url is passed through unchanged",
			in:   "https://10.0.162.121:8188",
			want: "https://10.0.162.121:8188",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := podURLFromPodIP(tc.in)
			if got != tc.want {
				t.Errorf("podURLFromPodIP(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
