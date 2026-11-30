// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package entry defines the core data types of the harness: an eval set
// and the entries it contains. These are pure data, with no I/O.
package entry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// Entry is one image-generation request: the unit an eval set is made
// of. The normalized fields (prompt, size, seed, input images) are what
// most providers consume. Native carries the exact ComfyUI request when
// the entry was captured from the dispatcher (or authored for exact
// replay), so a ComfyUI provider can resubmit it byte for byte.
type Entry struct {
	ID             string            `yaml:"id" json:"id"`
	Prompt         string            `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	NegativePrompt string            `yaml:"negative_prompt,omitempty" json:"negative_prompt,omitempty"`
	Width          int               `yaml:"width,omitempty" json:"width,omitempty"`
	Height         int               `yaml:"height,omitempty" json:"height,omitempty"`
	Seed           *int64            `yaml:"seed,omitempty" json:"seed,omitempty"`
	InputImages    []InputImage      `yaml:"input_images,omitempty" json:"input_images,omitempty"`
	Labels         map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Native         *Native           `yaml:"native,omitempty" json:"native,omitempty"`

	// ReferenceOutputs are images the entry already has: the original
	// output of a captured job, or a hand-picked reference image. The
	// report shows the first one next to the provider columns.
	ReferenceOutputs []OutputArtifact `yaml:"reference_outputs,omitempty" json:"reference_outputs,omitempty"`

	Source     EntrySource `yaml:"source,omitempty" json:"source,omitempty"`
	CapturedAt time.Time   `yaml:"captured_at,omitempty" json:"captured_at,omitempty"`

	// OriginalSubmittedAt / OriginalCompletedAt are the dispatcher-event
	// timestamps for a captured job. OriginalDurationMS is their
	// difference: generation time at capture, useful to compare against
	// the latency of the providers under test.
	OriginalSubmittedAt time.Time `yaml:"original_submitted_at,omitempty" json:"original_submitted_at,omitempty"`
	OriginalCompletedAt time.Time `yaml:"original_completed_at,omitempty" json:"original_completed_at,omitempty"`
	OriginalDurationMS  int64     `yaml:"original_duration_ms,omitempty" json:"original_duration_ms,omitempty"`
}

// Native is an exact ComfyUI request: a named dispatcher workflow plus
// node-ID-keyed input overrides, in the shape the dispatcher's jobs API
// accepts.
type Native struct {
	Workflow       string                    `yaml:"workflow" json:"workflow"`
	WorkflowSHA256 string                    `yaml:"workflow_sha256,omitempty" json:"workflow_sha256,omitempty"`
	Inputs         map[string]map[string]any `yaml:"inputs,omitempty" json:"inputs,omitempty"`
}

// WorkflowName returns the native workflow name, or "" when the entry
// has no native block.
func (e *Entry) WorkflowName() string {
	if e == nil || e.Native == nil {
		return ""
	}
	return e.Native.Workflow
}

// EntrySource records where an entry came from.
type EntrySource struct {
	Kind          string `yaml:"kind,omitempty" json:"kind,omitempty"` // "dispatcher-event", "file"
	EventType     string `yaml:"event_type,omitempty" json:"event_type,omitempty"`
	URI           string `yaml:"uri,omitempty" json:"uri,omitempty"`
	OriginalJobID string `yaml:"original_job_id,omitempty" json:"original_job_id,omitempty"`
}

// OutputArtifact describes one existing output image of an entry.
type OutputArtifact struct {
	Index     int    `yaml:"index" json:"index"`
	Filename  string `yaml:"filename,omitempty" json:"filename,omitempty"`
	URI       string `yaml:"uri,omitempty" json:"uri,omitempty"`
	SHA256    string `yaml:"sha256,omitempty" json:"sha256,omitempty"`
	SizeBytes int64  `yaml:"size_bytes,omitempty" json:"size_bytes,omitempty"`
	LocalPath string `yaml:"local_path,omitempty" json:"local_path,omitempty"`
}

// InputImage describes one input image of an entry (an image to edit,
// a sketch, a conditioning image).
type InputImage struct {
	// Filename is the name the image is uploaded under. Native inputs
	// that use the dispatcher's {"$file": "<name>"} placeholder refer to
	// images by this name.
	Filename       string `yaml:"filename" json:"filename"`
	StoredFilename string `yaml:"stored_filename,omitempty" json:"stored_filename,omitempty"`
	ContentType    string `yaml:"content_type,omitempty" json:"content_type,omitempty"`
	SizeBytes      int64  `yaml:"size_bytes,omitempty" json:"size_bytes,omitempty"`
	SHA256         string `yaml:"sha256,omitempty" json:"sha256,omitempty"`
	URI            string `yaml:"uri,omitempty" json:"uri,omitempty"`
	LocalPath      string `yaml:"local_path,omitempty" json:"local_path,omitempty"`
}

// Digest returns a content hash of everything about the entry that can
// change what a provider generates: the normalized fields, the native
// block and the input images' hashes. Labels, provenance and reference
// outputs are excluded. The run orchestrator folds this into each cell
// ID, so editing an entry invalidates exactly that entry's cached cells.
func (e *Entry) Digest() string {
	inputs := make([]string, len(e.InputImages))
	for i, in := range e.InputImages {
		inputs[i] = in.Filename + ":" + in.SHA256
	}
	canonical := struct {
		Prompt         string   `json:"prompt"`
		NegativePrompt string   `json:"negative_prompt"`
		Width          int      `json:"width"`
		Height         int      `json:"height"`
		Seed           *int64   `json:"seed"`
		InputImages    []string `json:"input_images"`
		Native         *Native  `json:"native"`
	}{e.Prompt, e.NegativePrompt, e.Width, e.Height, e.Seed, inputs, e.Native}
	// encoding/json sorts map keys, so the native inputs map encodes
	// deterministically.
	b, _ := json.Marshal(canonical)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// EvalSet is a versioned collection of entries: the manifest of a set.
type EvalSet struct {
	ID          string     `yaml:"id" json:"id"`
	Version     int        `yaml:"version" json:"version"`
	Description string     `yaml:"description,omitempty" json:"description,omitempty"`
	CreatedAt   time.Time  `yaml:"created_at,omitempty" json:"created_at,omitempty"`
	CreatedBy   string     `yaml:"created_by,omitempty" json:"created_by,omitempty"`
	Source      SetSource  `yaml:"source" json:"source"`
	Entries     []SetEntry `yaml:"entries" json:"entries"`
	Stats       SetStats   `yaml:"stats" json:"stats"`
}

// SetSource describes how the eval set was created.
type SetSource struct {
	Kind           string            `yaml:"kind" json:"kind"` // "dispatcher-events", "file"
	URI            string            `yaml:"uri,omitempty" json:"uri,omitempty"`
	HarvestWindow  *TimeWindow       `yaml:"harvest_window,omitempty" json:"harvest_window,omitempty"`
	WorkflowFilter []string          `yaml:"workflow_filter,omitempty" json:"workflow_filter,omitempty"`
	LabelFilter    map[string]string `yaml:"label_filter,omitempty" json:"label_filter,omitempty"`
}

// TimeWindow is a half-open [From, To) interval.
type TimeWindow struct {
	From time.Time `yaml:"from" json:"from"`
	To   time.Time `yaml:"to" json:"to"`
}

// SetEntry is a pointer from the manifest to an entry.
type SetEntry struct {
	ID   string `yaml:"id" json:"id"`
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
}

// SetStats summarizes an eval set.
type SetStats struct {
	EntryCount int            `yaml:"entry_count" json:"entry_count"`
	ByWorkflow map[string]int `yaml:"by_workflow,omitempty" json:"by_workflow,omitempty"`
}
