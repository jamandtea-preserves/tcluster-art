// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package store holds eval sets: a read interface the run orchestrator
// consumes, a local-filesystem store for harvested sets, and an
// in-memory set that sources build.
package store

import (
	"fmt"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
)

// SetReader is the read side of an eval set. The run orchestrator and
// the report only need this.
type SetReader interface {
	// ReadSet loads an eval set manifest.
	ReadSet(id string) (*entry.EvalSet, error)

	// ReadEntry loads a single entry by set and entry ID.
	ReadEntry(setID, entryID string) (*entry.Entry, error)

	// ReadReference loads the bytes of an entry's reference output at
	// the given index. Returns an os.IsNotExist-matching error when the
	// entry has no such reference.
	ReadReference(setID, entryID string, index int) ([]byte, error)

	// ReadInputImage loads the bytes of an entry's input image at the
	// given index. Returns an os.IsNotExist-matching error when the
	// image was recorded but its bytes were never fetched.
	ReadInputImage(setID, entryID string, index int) ([]byte, error)
}

// SetStore reads and writes eval sets.
type SetStore interface {
	SetReader

	// WriteSet persists a set: manifest, entries, reference outputs and
	// input images. Both blob maps use BlobKey(entryID, index) keys.
	// Either map may be empty.
	WriteSet(set *entry.EvalSet, entries []entry.Entry, references, inputs map[string][]byte) error

	// ListSets returns all stored set IDs.
	ListSets() ([]string, error)
}

// BlobKey is the key format for the reference and input blob maps.
func BlobKey(entryID string, index int) string {
	return fmt.Sprintf("%s:%d", entryID, index)
}
