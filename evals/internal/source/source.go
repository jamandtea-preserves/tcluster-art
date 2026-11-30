// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package source turns something outside the harness into an eval set.
//
// Two sources ship:
//
//   - FileSource reads a hand-written YAML eval set (prompt, size, seed,
//     input images, labels, optional native ComfyUI request).
//   - DispatcherEvents replays real traffic: it reads the platform
//     dispatcher's job events (from its Redis stream, or as NDJSON
//     from S3 or a local directory), stitches each completed job's
//     events together, and fetches the job's input and output images.
package source

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

// Source produces an eval set.
type Source interface {
	// Kind is the source kind recorded on the set ("file",
	// "dispatcher-events").
	Kind() string
	// Load builds the set in memory, including blob bytes.
	Load(ctx context.Context) (*store.MemSet, error)
}

// FieldMap says where a workflow's normalized fields live in its native
// inputs, as "node.field" references (for example prompt: "6.text").
// Empty references are left unset.
type FieldMap struct {
	Prompt         string `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	NegativePrompt string `yaml:"negative_prompt,omitempty" json:"negative_prompt,omitempty"`
	Width          string `yaml:"width,omitempty" json:"width,omitempty"`
	Height         string `yaml:"height,omitempty" json:"height,omitempty"`
	Seed           string `yaml:"seed,omitempty" json:"seed,omitempty"`
}

// Validate checks every reference has the node.field shape.
func (f FieldMap) Validate() error {
	for name, ref := range map[string]string{
		"prompt": f.Prompt, "negative_prompt": f.NegativePrompt,
		"width": f.Width, "height": f.Height, "seed": f.Seed,
	} {
		if ref == "" {
			continue
		}
		if _, _, ok := splitRef(ref); !ok {
			return fmt.Errorf("%s: %q is not a node.field reference", name, ref)
		}
	}
	return nil
}

func splitRef(ref string) (node, field string, ok bool) {
	node, field, ok = strings.Cut(ref, ".")
	return node, field, ok && node != "" && field != ""
}

// safeEntryID matches IDs usable as directory names.
var safeEntryID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidateID checks an eval set or entry ID is safe to use as a
// directory name.
func ValidateID(kind, id string) error {
	if !safeEntryID.MatchString(id) {
		return fmt.Errorf("%s id %q must be non-empty and use only letters, digits, '.', '_' and '-'", kind, id)
	}
	return nil
}

// contentTypeFor guesses an image content type from a filename.
func contentTypeFor(name string) string {
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

var errNoS3 = errors.New("s3:// location but no S3 client (configure AWS credentials, or mirror the images locally and set blobs_dir)")
