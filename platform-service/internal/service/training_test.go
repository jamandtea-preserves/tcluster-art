// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"fmt"
	"math"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/mlflow"
)

// TestPresetToTrainingType asserts every known preset maps to one of the
// training-type values that register.py and caption.py accept:
// {"character", "style", "object"}.
//
// This test exists because of an incident on 2026-04-13 where two LoRA
// training workflows (lora-training-1776101056 and lora-training-1776104728)
// completed the train-lora step successfully but failed the register-lora
// post-step with:
//
//	register.py: error: argument --training-type: invalid choice: 'custom'
//	(choose from 'character', 'style', 'object')
//
// Root cause: the Submit method translated preset -> trainingType via a
// switch that lacked a case for "custom", so the preset name leaked through
// as the training-type workflow parameter. register.py's argparse (correctly)
// rejected it. The fix extracted the mapping into presetToTrainingType and
// added cases for every known preset including custom.
//
// This test locks in the mapping so future preset additions cannot regress it.
func TestPresetToTrainingType(t *testing.T) {
	validTypes := map[string]struct{}{
		"character": {},
		"style":     {},
		"object":    {},
	}

	cases := []struct {
		preset string
		want   string
	}{
		// Presets that appear in presetConfig (valid Submit inputs)
		{preset: "character-quick", want: "character"},
		{preset: "character-quality", want: "character"},
		{preset: "style", want: "style"},
		{preset: "object", want: "object"},
		{preset: "qwen-style", want: "style"},
		{preset: "qwen-character", want: "character"},

		// Special-case preset: "custom" uses custom_params for hyperparams
		// and has no implicit training-type. Must default to "character"
		// to match the workflow template default and keep register.py happy.
		{preset: "custom", want: "character"},

		// Bare "character" is not a configured preset (presetConfig uses
		// "character-quick"/"character-quality"), but we accept it
		// defensively in presetToTrainingType so hand-crafted workflow
		// submissions with training-type-as-preset still map correctly.
		{preset: "character", want: "character"},

		// Unknown preset: must still map to a valid register.py choice
		// rather than leak through. In normal flow Submit rejects unknown
		// presets before this function runs, but defense-in-depth here
		// prevents a broken register step if that validation is ever
		// weakened or bypassed (e.g. a new preset added to presetConfig
		// but not to presetToTrainingType).
		{preset: "nonexistent-preset", want: "character"},
		{preset: "", want: "character"},
	}

	for _, tc := range cases {
		t.Run(tc.preset, func(t *testing.T) {
			got := presetToTrainingType(tc.preset)
			if got != tc.want {
				t.Errorf("presetToTrainingType(%q) = %q, want %q", tc.preset, got, tc.want)
			}
			if _, ok := validTypes[got]; !ok {
				t.Errorf(
					"presetToTrainingType(%q) returned %q which is not a valid "+
						"register.py/caption.py choice (must be one of character, style, object)",
					tc.preset, got,
				)
			}
		})
	}
}

// TestAllPresetConfigEntriesHaveTrainingType asserts that every preset
// configured in presetConfig (i.e. every preset Submit will accept) maps
// to a valid training-type. This catches the case where someone adds a
// new preset to presetConfig but forgets to update presetToTrainingType.
func TestAllPresetConfigEntriesHaveTrainingType(t *testing.T) {
	validTypes := map[string]struct{}{
		"character": {},
		"style":     {},
		"object":    {},
	}

	for preset := range presetConfig {
		t.Run(preset, func(t *testing.T) {
			got := presetToTrainingType(preset)
			if _, ok := validTypes[got]; !ok {
				t.Errorf(
					"preset %q in presetConfig maps to training-type %q which "+
						"is not a valid register.py/caption.py choice. Add a case "+
						"to presetToTrainingType in training.go.",
					preset, got,
				)
			}
		})
	}

	// "custom" is a special preset not in presetConfig (it uses CustomParams
	// instead of a lookup) but Submit still accepts it, so verify it too.
	t.Run("custom", func(t *testing.T) {
		got := presetToTrainingType("custom")
		if _, ok := validTypes[got]; !ok {
			t.Errorf("preset \"custom\" maps to training-type %q which is not valid", got)
		}
	})
}

// TestSummariseSeries locks in the summary statistics the training_metrics
// MCP tool relies on to answer "how is this run going?".  The fixture is a
// synthetic linear loss decay from 1.0 to ~0.21 over 80 steps — obviously
// trending down — so the first-half mean must exceed the last-half mean
// and the latest value must be the smallest point seen.  Anything else
// would mean an agent reading this tool gets the wrong answer.
func TestSummariseSeries(t *testing.T) {
	// Linear ramp down: y = 1.0 - 0.01 * step, for step in [0, 80).
	points := make([]mlflow.MetricPoint, 80)
	for i := range points {
		points[i] = mlflow.MetricPoint{
			Value: 1.0 - 0.01*float64(i),
			Step:  int64(i),
		}
	}

	s := summariseSeries("loss", points)

	if s.Key != "loss" {
		t.Errorf("Key = %q, want %q", s.Key, "loss")
	}
	if s.PointCount != 80 {
		t.Errorf("PointCount = %d, want 80", s.PointCount)
	}
	if s.LatestStep != 79 {
		t.Errorf("LatestStep = %d, want 79", s.LatestStep)
	}
	if !almostEqual(s.Latest, 0.21, 1e-9) {
		t.Errorf("Latest = %g, want ~0.21", s.Latest)
	}
	if !almostEqual(s.Min, 0.21, 1e-9) {
		t.Errorf("Min = %g, want ~0.21", s.Min)
	}
	if !almostEqual(s.Max, 1.0, 1e-9) {
		t.Errorf("Max = %g, want 1.0", s.Max)
	}
	if s.FirstHalfMean <= s.LastHalfMean {
		t.Errorf("trend direction: FirstHalfMean %g must be > LastHalfMean %g for a ramping-down series",
			s.FirstHalfMean, s.LastHalfMean)
	}
	// EMA with α=0.1 lags a falling ramp, so smoothed > latest.
	if s.Smoothed <= s.Latest {
		t.Errorf("Smoothed EMA %g should lag Latest %g on a falling series", s.Smoothed, s.Latest)
	}
	// Rolling average of last 50 samples (steps 30..79) on the ramp:
	// mean = 1.0 - 0.01 * ((30 + 79) / 2) = 1.0 - 0.545 = 0.455.
	if !almostEqual(s.RollingAvg50, 0.455, 1e-9) {
		t.Errorf("RollingAvg50 = %g, want ~0.455", s.RollingAvg50)
	}
	// Recent holds the last 30 points (steps 50..79).
	if len(s.Recent) != 30 {
		t.Errorf("Recent len = %d, want 30", len(s.Recent))
	}
	if len(s.Recent) > 0 && s.Recent[0].Step != 50 {
		t.Errorf("Recent[0].Step = %d, want 50", s.Recent[0].Step)
	}
}

func almostEqual(a, b, eps float64) bool {
	return math.Abs(a-b) < eps
}

// TestResourcesForGPUs locks in the cpu/memory request table for the
// train-lora pod as a function of DDP world size. Values are sized so that
// a 4-GPU run fits comfortably on half of a p4d.24xlarge (96 vCPU / 1113 GiB
// allocatable) and an 8-GPU run leaves headroom for the kubelet and node-
// level daemonsets rather than claiming the full 1024 GiB.
//
// Changing any of these values will silently shift the pod's scheduling
// footprint — update this test intentionally if the table needs to move.
func TestResourcesForGPUs(t *testing.T) {
	cases := []struct {
		numGPUs    int
		wantCPU    string
		wantMemory string
	}{
		{numGPUs: 1, wantCPU: "4", wantMemory: "32Gi"},
		{numGPUs: 2, wantCPU: "8", wantMemory: "64Gi"},
		{numGPUs: 4, wantCPU: "16", wantMemory: "128Gi"},
		{numGPUs: 8, wantCPU: "32", wantMemory: "240Gi"},
		// Unknown values fall back to the single-GPU budget. Submit()
		// validates num_gpus before this function is reached, so the
		// fallback is defense-in-depth — a future caller that skips
		// validation still gets a sane pod size rather than a crash.
		{numGPUs: 0, wantCPU: "4", wantMemory: "32Gi"},
		{numGPUs: 3, wantCPU: "4", wantMemory: "32Gi"},
		{numGPUs: 16, wantCPU: "4", wantMemory: "32Gi"},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("num_gpus=%d", tc.numGPUs), func(t *testing.T) {
			got := resourcesForGPUs(tc.numGPUs)
			if got.CPU != tc.wantCPU {
				t.Errorf("resourcesForGPUs(%d).CPU = %q, want %q", tc.numGPUs, got.CPU, tc.wantCPU)
			}
			if got.Memory != tc.wantMemory {
				t.Errorf("resourcesForGPUs(%d).Memory = %q, want %q", tc.numGPUs, got.Memory, tc.wantMemory)
			}
		})
	}
}

// TestTemplateRefForGPUs locks in the WorkflowTemplate name that Submit
// picks for each valid DDP world size. Each returned name MUST correspond
// to a real WorkflowTemplate file under gitops/platform/training/:
//
//	1 -> lora-training       (workflow-template.yaml)
//	2 -> lora-training-2gpu  (workflow-template-2gpu.yaml)
//	4 -> lora-training-4gpu  (workflow-template-4gpu.yaml)
//	8 -> lora-training-8gpu  (workflow-template-8gpu.yaml)
//
// The 1-GPU name is ALSO the fallback for unknown values — defense-in-depth
// only, because Submit validates against validNumGPUs first. If you add a
// new num_gpus value, add a case here, add a corresponding gitops variant
// file, and extend TestEveryValidNumGPUsHasTemplate below.
//
// This test exists because the original multi-GPU implementation
// parameterized Quantity fields in the single WorkflowTemplate and hit
// argo-workflows#10362 at submit time. See
// gitops/platform/training/workflow-template.yaml header comment for the
// full rationale behind the per-GPU template split.
func TestTemplateRefForGPUs(t *testing.T) {
	cases := []struct {
		numGPUs int
		want    string
	}{
		{numGPUs: 1, want: "lora-training"},
		{numGPUs: 2, want: "lora-training-2gpu"},
		{numGPUs: 4, want: "lora-training-4gpu"},
		{numGPUs: 8, want: "lora-training-8gpu"},
		// Defense-in-depth fallback for unvalidated input. Submit() rejects
		// these via validNumGPUs before calling templateRefForGPUs, but we
		// still want a sane default if a future refactor bypasses validation.
		{numGPUs: 0, want: "lora-training"},
		{numGPUs: 3, want: "lora-training"},
		{numGPUs: 16, want: "lora-training"},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("num_gpus=%d", tc.numGPUs), func(t *testing.T) {
			got := templateRefForGPUs(tc.numGPUs)
			if got != tc.want {
				t.Errorf("templateRefForGPUs(%d) = %q, want %q", tc.numGPUs, got, tc.want)
			}
		})
	}
}

// TestEveryValidNumGPUsHasTemplate prevents the silent-downsize footgun
// where a future maintainer adds a num_gpus value to validNumGPUs but
// forgets the corresponding switch case in templateRefForGPUs. Without
// this test, Submit would accept the new value, fall through to the
// 1-GPU template, and quietly run the job at the wrong size.
//
// If this test fails, the fix is:
//  1. Add a case N -> "lora-training-NNNgpu" in templateRefForGPUs.
//  2. Create gitops/platform/training/workflow-template-NNNgpu.yaml
//     with the hardcoded resources (mirror resourcesForGPUs).
//  3. Add the new file to gitops/platform/kustomization.yaml.
//  4. Add it to the trainer sed block in gitops/platform/ci/comfyui-build.yaml.
//  5. Extend TestTemplateRefForGPUs with the new case.
func TestEveryValidNumGPUsHasTemplate(t *testing.T) {
	for n := range validNumGPUs {
		if n == 1 {
			// 1 legitimately maps to the canonical "lora-training" name;
			// it's not a fallback, it's the intended answer.
			continue
		}
		ref := templateRefForGPUs(n)
		if ref == "lora-training" {
			t.Errorf(
				"validNumGPUs[%d]=true but templateRefForGPUs(%d)=%q "+
					"(the 1-GPU fallback). Add a switch case to templateRefForGPUs "+
					"and create gitops/platform/training/workflow-template-%dgpu.yaml.",
				n, n, ref, n,
			)
		}
	}
}

// TestValidNumGPUs asserts the allow-list is exactly {1, 2, 4, 8}. This
// locks in the validation Submit() performs: 3-GPU runs break NVLink
// bandwidth symmetry on p4d, 5/6/7-GPU runs are unusual shapes, and values
// above 8 exceed the p4d node's physical GPU count. If we move off p4d
// or switch to gang-scheduled multi-node training, this set changes.
func TestValidNumGPUs(t *testing.T) {
	want := map[int]bool{1: true, 2: true, 4: true, 8: true}

	for n, expected := range want {
		if validNumGPUs[n] != expected {
			t.Errorf("validNumGPUs[%d] = %v, want %v", n, validNumGPUs[n], expected)
		}
	}

	for _, n := range []int{0, 3, 5, 6, 7, 9, 16, -1} {
		if validNumGPUs[n] {
			t.Errorf("validNumGPUs[%d] = true, want false (only 1/2/4/8 are valid)", n)
		}
	}

	if len(validNumGPUs) != len(want) {
		t.Errorf("validNumGPUs has %d entries, want %d (set = %v)", len(validNumGPUs), len(want), validNumGPUs)
	}
}
