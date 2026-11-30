// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package imgutil_test

import (
	"bytes"
	"image/color"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

func TestPlaceholderDeterministicAndDistinct(t *testing.T) {
	a1 := imgutil.Placeholder("a", 1024, 768)
	a2 := imgutil.Placeholder("a", 1024, 768)
	b := imgutil.Placeholder("b", 1024, 768)
	if !bytes.Equal(a1, a2) {
		t.Error("same key should give identical bytes")
	}
	if bytes.Equal(a1, b) {
		t.Error("different keys should give different bytes")
	}
	w, h, format, ok := imgutil.Info(a1)
	if !ok || format != "png" {
		t.Fatalf("Info = %d %d %q %v", w, h, format, ok)
	}
	if w != 96 || h != 72 {
		t.Errorf("placeholder dims = %dx%d, want 96x72 (aspect kept, long side 96)", w, h)
	}
	if w, h, _, _ := imgutil.Info(imgutil.Placeholder("x", 0, 0)); w != 64 || h != 64 {
		t.Errorf("default placeholder dims = %dx%d, want 64x64", w, h)
	}
}

func TestSolidAndInfo(t *testing.T) {
	data := imgutil.Solid(color.RGBA{200, 30, 30, 255}, 8, 8)
	w, h, format, ok := imgutil.Info(data)
	if !ok || w != 8 || h != 8 || format != "png" {
		t.Errorf("Info = %d %d %q %v", w, h, format, ok)
	}
	if _, _, _, ok := imgutil.Info([]byte("not an image")); ok {
		t.Error("Info should reject non-image bytes")
	}
}
