// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMetadata(t *testing.T) {
	tests := []struct {
		name         string
		files        map[string]string // filename -> content
		expectCount  int
		expectKeys   []string
		expectErr    bool
		errSubstring string
	}{
		{
			name: "valid generation metadata",
			files: map[string]string{
				"txt2img.meta.json": `{
					"description": "Text to image",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"},
					"size": {
						"width": {"node": "5", "field": "width"},
						"height": {"node": "5", "field": "height"}
					}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"txt2img"},
		},
		{
			name: "valid edit metadata",
			files: map[string]string{
				"img2img.meta.json": `{
					"description": "Image to image",
					"type": "edit",
					"prompt": {"node": "2", "field": "text"},
					"image": {"node": "10", "field": "image"}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"img2img"},
		},
		{
			name: "valid both metadata",
			files: map[string]string{
				"universal.meta.json": `{
					"description": "Universal workflow",
					"type": "both",
					"prompt": {"node": "2", "field": "text"},
					"image": {"node": "10", "field": "image"}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"universal"},
		},
		{
			name: "non-meta.json files are ignored",
			files: map[string]string{
				"workflow.json":   `{"1": {}}`,
				"readme.txt":      `Some text`,
				"valid.meta.json": `{"description": "ok", "type": "generation", "prompt": {"node": "1", "field": "text"}}`,
			},
			expectCount: 1,
			expectKeys:  []string{"valid"},
		},
		{
			name: "invalid type returns error",
			files: map[string]string{
				"bad.meta.json": `{
					"description": "Bad type",
					"type": "invalid",
					"prompt": {"node": "2", "field": "text"}
				}`,
			},
			expectErr:    true,
			errSubstring: "invalid type",
		},
		{
			name:        "empty directory returns empty map",
			files:       map[string]string{},
			expectCount: 0,
		},
		{
			name: "missing optional fields are nil",
			files: map[string]string{
				"minimal.meta.json": `{
					"description": "Minimal",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"minimal"},
		},
		{
			name: "multiple meta.json files loaded",
			files: map[string]string{
				"a.meta.json": `{"description": "A", "type": "generation", "prompt": {"node": "1", "field": "text"}}`,
				"b.meta.json": `{"description": "B", "type": "edit", "prompt": {"node": "2", "field": "text"}, "image": {"node": "3", "field": "image"}}`,
				"c.meta.json": `{"description": "C", "type": "both", "prompt": {"node": "4", "field": "text"}, "image": {"node": "5", "field": "image"}}`,
			},
			expectCount: 3,
			expectKeys:  []string{"a", "b", "c"},
		},
		{
			name: "valid pool_class critical",
			files: map[string]string{
				"prod.meta.json": `{
					"description": "Production workflow",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"},
					"resources": {"peak_vram_mib": 32000, "pool_class": "critical"}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"prod"},
		},
		{
			name: "valid pool_class standard",
			files: map[string]string{
				"dev.meta.json": `{
					"description": "Dev workflow",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"},
					"resources": {"peak_vram_mib": 32000, "pool_class": "standard"}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"dev"},
		},
		{
			name: "omitted pool_class is valid",
			files: map[string]string{
				"noclass.meta.json": `{
					"description": "No pool class",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"},
					"resources": {"peak_vram_mib": 32000}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"noclass"},
		},
		{
			name: "invalid pool_class returns error",
			files: map[string]string{
				"bad.meta.json": `{
					"description": "Bad pool class",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"},
					"resources": {"peak_vram_mib": 32000, "pool_class": "premium"}
				}`,
			},
			expectErr:    true,
			errSubstring: "invalid pool_class",
		},
		{
			name: "invalid JSON returns error",
			files: map[string]string{
				"broken.meta.json": `{not valid json`,
			},
			expectErr:    true,
			errSubstring: "parsing metadata",
		},
		{
			name: "quality presets loaded correctly",
			files: map[string]string{
				"presets.meta.json": `{
					"description": "With presets",
					"type": "generation",
					"prompt": {"node": "2", "field": "text"},
					"quality_presets": {
						"standard": {"3": {"steps": 20, "cfg": 7.0}},
						"hd": {"3": {"steps": 40, "cfg": 8.5}}
					}
				}`,
			},
			expectCount: 1,
			expectKeys:  []string{"presets"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for filename, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			result, err := LoadMetadata(dir)

			if tt.expectErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errSubstring != "" {
					if got := err.Error(); !contains(got, tt.errSubstring) {
						t.Errorf("expected error containing %q, got %q", tt.errSubstring, got)
					}
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(result) != tt.expectCount {
				t.Errorf("expected %d entries, got %d", tt.expectCount, len(result))
			}

			for _, key := range tt.expectKeys {
				if _, ok := result[key]; !ok {
					t.Errorf("expected key %q in result", key)
				}
			}
		})
	}
}

func TestLoadMetadataOptionalFieldsNil(t *testing.T) {
	dir := t.TempDir()
	content := `{
		"description": "Minimal",
		"type": "generation",
		"prompt": {"node": "2", "field": "text"}
	}`
	if err := os.WriteFile(filepath.Join(dir, "minimal.meta.json"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := LoadMetadata(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	meta := result["minimal"]
	if meta == nil {
		t.Fatal("expected metadata for 'minimal'")
	}

	if meta.NegativePrompt != nil {
		t.Error("expected NegativePrompt to be nil")
	}
	if meta.Size != nil {
		t.Error("expected Size to be nil")
	}
	if meta.Image != nil {
		t.Error("expected Image to be nil")
	}
	if meta.Extra != nil {
		t.Error("expected Extra to be nil")
	}
	if meta.QualityPresets != nil {
		t.Error("expected QualityPresets to be nil")
	}
}

func TestLoadMetadataFieldValues(t *testing.T) {
	dir := t.TempDir()
	content := `{
		"description": "Full workflow",
		"type": "both",
		"prompt": {"node": "2", "field": "text"},
		"negative_prompt": {"node": "4", "field": "text"},
		"size": {
			"width": {"node": "5", "field": "width"},
			"height": {"node": "5", "field": "height"}
		},
		"image": {"node": "10", "field": "image"},
		"extra": {
			"steps": {"node": "3", "field": "steps"},
			"seed": {"node": "3", "field": "seed"}
		},
		"quality_presets": {
			"standard": {"3": {"steps": 20}},
			"hd": {"3": {"steps": 40}}
		}
	}`
	if err := os.WriteFile(filepath.Join(dir, "full.meta.json"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := LoadMetadata(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	meta := result["full"]
	if meta == nil {
		t.Fatal("expected metadata for 'full'")
	}

	if meta.Description != "Full workflow" {
		t.Errorf("expected description %q, got %q", "Full workflow", meta.Description)
	}
	if meta.Type != "both" {
		t.Errorf("expected type %q, got %q", "both", meta.Type)
	}
	if meta.Prompt.Node != "2" || meta.Prompt.Field != "text" {
		t.Errorf("unexpected prompt field ref: %+v", meta.Prompt)
	}
	if meta.NegativePrompt == nil || meta.NegativePrompt.Node != "4" || meta.NegativePrompt.Field != "text" {
		t.Errorf("unexpected negative_prompt field ref: %+v", meta.NegativePrompt)
	}
	if meta.Size == nil {
		t.Fatal("expected size to be non-nil")
	}
	if meta.Size.Width.Node != "5" || meta.Size.Width.Field != "width" {
		t.Errorf("unexpected size width: %+v", meta.Size.Width)
	}
	if meta.Size.Height.Node != "5" || meta.Size.Height.Field != "height" {
		t.Errorf("unexpected size height: %+v", meta.Size.Height)
	}
	if meta.Image == nil || meta.Image.Node != "10" || meta.Image.Field != "image" {
		t.Errorf("unexpected image field ref: %+v", meta.Image)
	}
	if len(meta.Extra) != 2 {
		t.Errorf("expected 2 extra fields, got %d", len(meta.Extra))
	}
	if ref, ok := meta.Extra["steps"]; !ok || ref.Node != "3" || ref.Field != "steps" {
		t.Errorf("unexpected extra steps: %+v", meta.Extra["steps"])
	}
	if len(meta.QualityPresets) != 2 {
		t.Errorf("expected 2 quality presets, got %d", len(meta.QualityPresets))
	}
	if _, ok := meta.QualityPresets["standard"]; !ok {
		t.Error("expected 'standard' quality preset")
	}
	if _, ok := meta.QualityPresets["hd"]; !ok {
		t.Error("expected 'hd' quality preset")
	}
}

func TestLoadMetadataNonexistentDir(t *testing.T) {
	_, err := LoadMetadata("/nonexistent/path/that/does/not/exist")
	if err == nil {
		t.Error("expected error for nonexistent directory")
	}
}

// contains reports whether s contains substr.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
