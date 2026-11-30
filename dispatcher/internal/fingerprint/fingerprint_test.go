// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package fingerprint

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFingerprintWorkflow_SDXLCheckpoint(t *testing.T) {
	workflow := json.RawMessage(`{
		"1": {
			"class_type": "CheckpointLoaderSimple",
			"inputs": {"ckpt_name": "SDXL/sd_xl_base_1.0.safetensors"}
		},
		"2": {
			"class_type": "EmptyLatentImage",
			"inputs": {"width": 512, "height": 512, "batch_size": 1}
		},
		"5": {
			"class_type": "CLIPTextEncode",
			"inputs": {"text": "a cat", "clip": ["1", 1]}
		},
		"7": {
			"class_type": "KSampler",
			"inputs": {
				"seed": 42, "steps": 20, "cfg": 8,
				"sampler_name": "euler", "scheduler": "simple", "denoise": 1,
				"model": ["1", 0], "positive": ["5", 0], "negative": ["5", 0],
				"latent_image": ["2", 0]
			}
		}
	}`)

	m, err := FingerprintWorkflow("sdxl-test", workflow)
	if err != nil {
		t.Fatalf("FingerprintWorkflow: %v", err)
	}

	if m.Name != "sdxl-test" {
		t.Errorf("Name = %q, want %q", m.Name, "sdxl-test")
	}
	if m.Checkpoint != "SDXL/sd_xl_base_1.0.safetensors" {
		t.Errorf("Checkpoint = %q, want %q", m.Checkpoint, "SDXL/sd_xl_base_1.0.safetensors")
	}
	if len(m.SecondaryModels) != 0 {
		t.Errorf("SecondaryModels = %v, want empty", m.SecondaryModels)
	}
	if len(m.Loras) != 0 {
		t.Errorf("Loras = %v, want empty", m.Loras)
	}
	// Per TC-015-03, fingerprinting no longer computes VRAM itself —
	// the caller injects peak_vram_mib from the workflow's .meta.json.
	if m.PeakVRAMMib != 0 {
		t.Errorf("PeakVRAMMib = %d, want 0 (fingerprint must not estimate VRAM)", m.PeakVRAMMib)
	}
	if m.Pool != "SDXL/sd_xl_base_1.0.safetensors" {
		t.Errorf("Pool = %q, want %q", m.Pool, "SDXL/sd_xl_base_1.0.safetensors")
	}
	if len(m.AllModels) != 1 {
		t.Fatalf("AllModels length = %d, want 1", len(m.AllModels))
	}
	if m.AllModels[0].Role != RolePrimary {
		t.Errorf("AllModels[0].Role = %q, want %q", m.AllModels[0].Role, RolePrimary)
	}
}

func TestFingerprintWorkflow_MultiModel(t *testing.T) {
	workflow := json.RawMessage(`{
		"1": {
			"class_type": "CheckpointLoaderSimple",
			"inputs": {"ckpt_name": "flux1-dev.safetensors"}
		},
		"2": {
			"class_type": "ControlNetLoader",
			"inputs": {"control_net_name": "controlnet-canny-sdxl.safetensors"}
		},
		"3": {
			"class_type": "VAELoader",
			"inputs": {"vae_name": "sdxl-vae-fp16.safetensors"}
		},
		"4": {
			"class_type": "LoraLoader",
			"inputs": {"lora_name": "detail-tweaker.safetensors"}
		},
		"5": {
			"class_type": "CLIPLoader",
			"inputs": {"clip_name": "clip-vit-large.safetensors"}
		},
		"6": {
			"class_type": "IPAdapterModelLoader",
			"inputs": {"ipadapter_file": "ip-adapter-plus.safetensors"}
		},
		"7": {
			"class_type": "UpscaleModelLoader",
			"inputs": {"model_name": "4x-ultrasharp.safetensors"}
		}
	}`)

	m, err := FingerprintWorkflow("multi", workflow)
	if err != nil {
		t.Fatalf("FingerprintWorkflow: %v", err)
	}

	if m.Checkpoint != "flux1-dev.safetensors" {
		t.Errorf("Checkpoint = %q, want %q", m.Checkpoint, "flux1-dev.safetensors")
	}
	// Secondary models: ControlNet, VAE, CLIP, IPAdapter, Upscale = 5
	if len(m.SecondaryModels) != 5 {
		t.Errorf("SecondaryModels count = %d, want 5; got %v", len(m.SecondaryModels), m.SecondaryModels)
	}
	if len(m.Loras) != 1 {
		t.Errorf("Loras count = %d, want 1", len(m.Loras))
	}
	if m.Loras[0] != "detail-tweaker.safetensors" {
		t.Errorf("Loras[0] = %q, want %q", m.Loras[0], "detail-tweaker.safetensors")
	}
	if len(m.AllModels) != 7 {
		t.Errorf("AllModels count = %d, want 7", len(m.AllModels))
	}

	// VRAM must NOT be computed by fingerprint — that's the operator's job
	// via resources.peak_vram_mib in the meta file (TC-015-03).
	if m.PeakVRAMMib != 0 {
		t.Errorf("PeakVRAMMib = %d, want 0", m.PeakVRAMMib)
	}
}

func TestFingerprintWorkflow_MultiplePrimaries(t *testing.T) {
	// When multiple primaries exist, the first by sorted node ID wins.
	workflow := json.RawMessage(`{
		"2": {
			"class_type": "UNETLoader",
			"inputs": {"unet_name": "unet-second.safetensors"}
		},
		"1": {
			"class_type": "CheckpointLoaderSimple",
			"inputs": {"ckpt_name": "checkpoint-first.safetensors"}
		}
	}`)

	m, err := FingerprintWorkflow("dual-primary", workflow)
	if err != nil {
		t.Fatalf("FingerprintWorkflow: %v", err)
	}

	// Node "1" sorts before "2", so its checkpoint wins.
	if m.Checkpoint != "checkpoint-first.safetensors" {
		t.Errorf("Checkpoint = %q, want %q", m.Checkpoint, "checkpoint-first.safetensors")
	}
}

// GGUF-quantized UNets and model-only LoRAs must fingerprint like their
// safetensors / LoraLoader counterparts: the GGUF file is the pool key and
// the LoRA is transparent. Without these entries a GGUF workflow got an
// empty checkpoint and fell into an "unknown" pool.
func TestFingerprintWorkflow_GGUFAndModelOnlyLoRA(t *testing.T) {
	wf := json.RawMessage(`{
		"1": {"class_type": "UnetLoaderGGUF", "inputs": {"unet_name": "qwen-image-edit-Q8_0.gguf"}},
		"2": {"class_type": "LoraLoaderModelOnly", "inputs": {"model": ["1", 0], "lora_name": "lightning-4steps.safetensors", "strength_model": 1.0}},
		"3": {"class_type": "CLIPLoader", "inputs": {"clip_name": "qwen_2.5_vl_7b_fp8_scaled.safetensors", "type": "qwen_image"}},
		"4": {"class_type": "VAELoader", "inputs": {"vae_name": "qwen_image_vae.safetensors"}}
	}`)
	m, err := FingerprintWorkflow("edit-gguf", wf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m.Checkpoint != "qwen-image-edit-Q8_0.gguf" {
		t.Errorf("Checkpoint = %q, want the GGUF unet", m.Checkpoint)
	}
	if m.Pool != m.Checkpoint {
		t.Errorf("Pool = %q, want %q", m.Pool, m.Checkpoint)
	}
	if len(m.Loras) != 1 || m.Loras[0] != "lightning-4steps.safetensors" {
		t.Errorf("Loras = %v, want [lightning-4steps.safetensors]", m.Loras)
	}
	if len(m.SecondaryModels) != 2 {
		t.Errorf("SecondaryModels = %v, want 2 entries", m.SecondaryModels)
	}
}

func TestFingerprintWorkflow_InvalidJSON(t *testing.T) {
	_, err := FingerprintWorkflow("bad", json.RawMessage(`{invalid`))
	if err == nil {
		t.Error("expected error for invalid JSON, got nil")
	}
}

func TestFingerprintWorkflow_EmptyWorkflow(t *testing.T) {
	m, err := FingerprintWorkflow("empty", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("FingerprintWorkflow: %v", err)
	}
	if m.Checkpoint != "" {
		t.Errorf("Checkpoint = %q, want empty", m.Checkpoint)
	}
	if len(m.AllModels) != 0 {
		t.Errorf("AllModels = %v, want empty", m.AllModels)
	}
}

func TestFingerprintAll(t *testing.T) {
	workflows := map[string]json.RawMessage{
		"wf1": json.RawMessage(`{
			"1": {"class_type": "CheckpointLoaderSimple", "inputs": {"ckpt_name": "sd15.safetensors"}}
		}`),
		"wf2": json.RawMessage(`{
			"1": {"class_type": "CheckpointLoaderSimple", "inputs": {"ckpt_name": "flux-dev.safetensors"}}
		}`),
	}

	result, err := FingerprintAll(workflows)
	if err != nil {
		t.Fatalf("FingerprintAll: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("result count = %d, want 2", len(result))
	}
	if result["wf1"].Checkpoint != "sd15.safetensors" {
		t.Errorf("wf1 checkpoint = %q, want %q", result["wf1"].Checkpoint, "sd15.safetensors")
	}
	if result["wf2"].Checkpoint != "flux-dev.safetensors" {
		t.Errorf("wf2 checkpoint = %q, want %q", result["wf2"].Checkpoint, "flux-dev.safetensors")
	}
}

func TestLoadWorkflowPeakVRAM(t *testing.T) {
	dir := t.TempDir()

	// Valid meta file with peak_vram_mib declared.
	validPath := filepath.Join(dir, "valid.meta.json")
	validContent := `{
		"description": "ok",
		"type": "generation",
		"prompt": {"node": "1", "field": "text"},
		"resources": {
			"peak_vram_mib": 47104,
			"peak_vram_source": "measured-2026-04-12"
		}
	}`
	if err := os.WriteFile(validPath, []byte(validContent), 0o644); err != nil {
		t.Fatal(err)
	}
	peak, source, err := LoadWorkflowPeakVRAM(validPath)
	if err != nil {
		t.Fatalf("LoadWorkflowPeakVRAM(valid): %v", err)
	}
	if peak != 47104 {
		t.Errorf("peak = %d, want 47104", peak)
	}
	if source != "measured-2026-04-12" {
		t.Errorf("source = %q, want %q", source, "measured-2026-04-12")
	}

	// Meta file without resources block — should return ErrMissingPeakVRAM.
	missingPath := filepath.Join(dir, "missing.meta.json")
	missingContent := `{
		"description": "no vram",
		"type": "generation",
		"prompt": {"node": "1", "field": "text"}
	}`
	if err := os.WriteFile(missingPath, []byte(missingContent), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadWorkflowPeakVRAM(missingPath)
	if err == nil {
		t.Error("expected error for missing resources block, got nil")
	}
	if !errors.Is(err, ErrMissingPeakVRAM) {
		t.Errorf("expected ErrMissingPeakVRAM, got %v", err)
	}

	// Meta file with zero peak_vram_mib — should also return ErrMissingPeakVRAM.
	zeroPath := filepath.Join(dir, "zero.meta.json")
	zeroContent := `{
		"description": "zero vram",
		"type": "generation",
		"prompt": {"node": "1", "field": "text"},
		"resources": {"peak_vram_mib": 0}
	}`
	if err := os.WriteFile(zeroPath, []byte(zeroContent), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadWorkflowPeakVRAM(zeroPath)
	if !errors.Is(err, ErrMissingPeakVRAM) {
		t.Errorf("expected ErrMissingPeakVRAM for zero value, got %v", err)
	}

	// Non-existent file — should return a file-read error (not ErrMissingPeakVRAM).
	_, _, err = LoadWorkflowPeakVRAM(filepath.Join(dir, "nope.meta.json"))
	if err == nil {
		t.Error("expected error for non-existent file, got nil")
	}
	if errors.Is(err, ErrMissingPeakVRAM) {
		t.Error("non-existent file should not report ErrMissingPeakVRAM")
	}
}
