// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrInvalidInput marks errors caused by a caller's input, so handlers can
// answer 400 rather than 500.
var ErrInvalidInput = errors.New("invalid input")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
}

// modelFileNameRe is a plain file name for the shared model volume: no path
// separators, not starting with a dot.
var modelFileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

// ValidateModelFileName checks a caller-supplied file name before it is used
// as a path on the shared model volume.
func ValidateModelFileName(name string) error {
	if !modelFileNameRe.MatchString(name) || strings.Contains(name, "..") {
		return invalidf("invalid file name %q: use letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	return nil
}

// trainingOutputPrefix is where training jobs write checkpoints in the
// datasets bucket (see TrainingService and LoRAService.Get).
const trainingOutputPrefix = "outputs/"

// ValidateCheckpointKey checks that an S3 key names a training checkpoint,
// so a caller can't copy an arbitrary object from the bucket onto the model
// volume.
func ValidateCheckpointKey(key string) error {
	if !strings.HasPrefix(key, trainingOutputPrefix) || !strings.HasSuffix(key, ".safetensors") {
		return invalidf("s3_key must be a .safetensors file under %s", trainingOutputPrefix)
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return invalidf("invalid s3_key %q", key)
		}
	}
	return nil
}
