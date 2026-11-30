// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"testing"
)

func TestValidateModelFileName(t *testing.T) {
	for _, ok := range []string{"my-style-step-750", "model.safetensors", "Qwen_Image_v2.1"} {
		if err := ValidateModelFileName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "../x", "a/b", ".hidden", "a..b", "x\x00", "-x"} {
		if err := ValidateModelFileName(bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%q: got %v, want ErrInvalidInput", bad, err)
		}
	}
}

func TestValidateCheckpointKey(t *testing.T) {
	ok := "outputs/my-style/train-abc/checkpoints/step-750.safetensors"
	if err := ValidateCheckpointKey(ok); err != nil {
		t.Errorf("%q: %v", ok, err)
	}
	for _, bad := range []string{
		"datasets/x/image.png",
		"outputs/../datasets/secret.safetensors",
		"outputs//x.safetensors",
		"outputs/x/model.bin",
		"/outputs/x.safetensors",
	} {
		if err := ValidateCheckpointKey(bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%q: got %v, want ErrInvalidInput", bad, err)
		}
	}
}
