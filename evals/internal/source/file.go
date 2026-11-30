// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

// FileSource reads a YAML eval set. Paths inside the file (input and
// reference images) are relative to the file.
//
//	id: example-prompts
//	version: 1
//	description: ...
//	entries:
//	  - id: red-bicycle
//	    prompt: a red bicycle leaning on a brick wall
//	    negative_prompt: blurry, low quality
//	    width: 1024
//	    height: 1024
//	    seed: 42
//	    input_images: [images/sketch.png]
//	    reference_image: images/expected.png
//	    labels: {category: still-life}
//	    native:                      # optional exact ComfyUI request
//	      workflow: text-to-image
//	      inputs: {"6": {text: "..."}}
type FileSource struct {
	Path string
}

// FileSet is the on-disk schema of a YAML eval set.
type FileSet struct {
	ID          string      `yaml:"id"`
	Version     int         `yaml:"version,omitempty"`
	Description string      `yaml:"description,omitempty"`
	Entries     []FileEntry `yaml:"entries"`
}

// FileEntry is one entry in a YAML eval set.
type FileEntry struct {
	ID             string            `yaml:"id"`
	Prompt         string            `yaml:"prompt,omitempty"`
	NegativePrompt string            `yaml:"negative_prompt,omitempty"`
	Width          int               `yaml:"width,omitempty"`
	Height         int               `yaml:"height,omitempty"`
	Seed           *int64            `yaml:"seed,omitempty"`
	InputImages    []string          `yaml:"input_images,omitempty"`
	ReferenceImage string            `yaml:"reference_image,omitempty"`
	Labels         map[string]string `yaml:"labels,omitempty"`
	Native         *entry.Native     `yaml:"native,omitempty"`
}

// Kind returns "file".
func (s *FileSource) Kind() string { return "file" }

// Load parses and validates the file, reads every referenced image, and
// returns the set.
func (s *FileSource) Load(_ context.Context) (*store.MemSet, error) {
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return nil, fmt.Errorf("read eval set: %w", err)
	}
	var fs FileSet
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fs); err != nil {
		return nil, fmt.Errorf("parse eval set %s: %w", s.Path, err)
	}
	if err := fs.Validate(); err != nil {
		return nil, fmt.Errorf("eval set %s: %w", s.Path, err)
	}

	baseDir := filepath.Dir(s.Path)
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(baseDir, p)
	}

	set := &entry.EvalSet{
		ID:          fs.ID,
		Version:     fs.Version,
		Description: fs.Description,
		CreatedBy:   "imgevals",
		Source:      entry.SetSource{Kind: "file", URI: s.Path},
	}

	entries := make([]entry.Entry, 0, len(fs.Entries))
	references := map[string][]byte{}
	inputs := map[string][]byte{}
	for _, fe := range fs.Entries {
		e := entry.Entry{
			ID:             fe.ID,
			Prompt:         fe.Prompt,
			NegativePrompt: fe.NegativePrompt,
			Width:          fe.Width,
			Height:         fe.Height,
			Seed:           fe.Seed,
			Labels:         fe.Labels,
			Native:         fe.Native,
			Source:         entry.EntrySource{Kind: "file", URI: s.Path},
		}
		for i, p := range fe.InputImages {
			b, err := os.ReadFile(resolve(p))
			if err != nil {
				return nil, fmt.Errorf("entry %s: input_images[%d]: %w", fe.ID, i, err)
			}
			e.InputImages = append(e.InputImages, entry.InputImage{
				Filename:    filepath.Base(p),
				ContentType: contentTypeFor(p),
				SizeBytes:   int64(len(b)),
				SHA256:      sha256Hex(b),
				URI:         p,
			})
			inputs[store.BlobKey(fe.ID, i)] = b
		}
		if fe.ReferenceImage != "" {
			b, err := os.ReadFile(resolve(fe.ReferenceImage))
			if err != nil {
				return nil, fmt.Errorf("entry %s: reference_image: %w", fe.ID, err)
			}
			e.ReferenceOutputs = []entry.OutputArtifact{{
				Index:     0,
				Filename:  filepath.Base(fe.ReferenceImage),
				URI:       fe.ReferenceImage,
				SHA256:    sha256Hex(b),
				SizeBytes: int64(len(b)),
			}}
			references[store.BlobKey(fe.ID, 0)] = b
		}
		entries = append(entries, e)
	}
	return store.NewMemSet(set, entries, references, inputs), nil
}

// Validate checks the set's structure (not the referenced files).
// Version defaults to 1.
func (fs *FileSet) Validate() error {
	if err := ValidateID("eval set", fs.ID); err != nil {
		return err
	}
	if fs.Version == 0 {
		fs.Version = 1
	}
	if fs.Version < 0 {
		return fmt.Errorf("version must be >= 1, got %d", fs.Version)
	}
	if len(fs.Entries) == 0 {
		return errors.New("entries must not be empty")
	}
	seen := map[string]bool{}
	for i, e := range fs.Entries {
		if err := ValidateID(fmt.Sprintf("entries[%d]", i), e.ID); err != nil {
			return err
		}
		if seen[e.ID] {
			return fmt.Errorf("entry id %q is used twice", e.ID)
		}
		seen[e.ID] = true
		if e.Prompt == "" && e.Native == nil {
			return fmt.Errorf("entry %s: needs a prompt or a native block", e.ID)
		}
		if e.Native != nil && e.Native.Workflow == "" {
			return fmt.Errorf("entry %s: native.workflow is required", e.ID)
		}
		if (e.Width == 0) != (e.Height == 0) || e.Width < 0 || e.Height < 0 {
			return fmt.Errorf("entry %s: set both width and height (positive) or neither", e.ID)
		}
	}
	return nil
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
