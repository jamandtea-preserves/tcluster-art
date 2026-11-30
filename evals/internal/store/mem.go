// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"os"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
)

// MemSet is an eval set held fully in memory: what a source produces.
// It implements SetReader, so a run can consume a source directly, and
// it can be persisted with SetStore.WriteSet.
type MemSet struct {
	Set     *entry.EvalSet
	Entries []entry.Entry
	// References and Inputs hold blob bytes keyed by BlobKey.
	References map[string][]byte
	Inputs     map[string][]byte
}

// NewMemSet builds a MemSet and fills in the manifest's entry list and
// stats from entries.
func NewMemSet(set *entry.EvalSet, entries []entry.Entry, references, inputs map[string][]byte) *MemSet {
	if references == nil {
		references = map[string][]byte{}
	}
	if inputs == nil {
		inputs = map[string][]byte{}
	}
	set.Entries = make([]entry.SetEntry, len(entries))
	byWorkflow := map[string]int{}
	for i := range entries {
		set.Entries[i] = entry.SetEntry{ID: entries[i].ID, Path: "entries/" + entries[i].ID}
		if wf := entries[i].WorkflowName(); wf != "" {
			byWorkflow[wf]++
		}
	}
	set.Stats = entry.SetStats{EntryCount: len(entries)}
	if len(byWorkflow) > 0 {
		set.Stats.ByWorkflow = byWorkflow
	}
	return &MemSet{Set: set, Entries: entries, References: references, Inputs: inputs}
}

// Write persists the set into a SetStore.
func (m *MemSet) Write(s SetStore) error {
	return s.WriteSet(m.Set, m.Entries, m.References, m.Inputs)
}

func (m *MemSet) ReadSet(id string) (*entry.EvalSet, error) {
	if m.Set == nil || m.Set.ID != id {
		return nil, fmt.Errorf("eval set %q: %w", id, os.ErrNotExist)
	}
	return m.Set, nil
}

func (m *MemSet) ReadEntry(setID, entryID string) (*entry.Entry, error) {
	if _, err := m.ReadSet(setID); err != nil {
		return nil, err
	}
	for i := range m.Entries {
		if m.Entries[i].ID == entryID {
			e := m.Entries[i]
			return &e, nil
		}
	}
	return nil, fmt.Errorf("entry %q: %w", entryID, os.ErrNotExist)
}

func (m *MemSet) ReadReference(setID, entryID string, index int) ([]byte, error) {
	return m.blob(m.References, setID, entryID, index)
}

func (m *MemSet) ReadInputImage(setID, entryID string, index int) ([]byte, error) {
	return m.blob(m.Inputs, setID, entryID, index)
}

func (m *MemSet) blob(blobs map[string][]byte, setID, entryID string, index int) ([]byte, error) {
	if _, err := m.ReadSet(setID); err != nil {
		return nil, err
	}
	data, ok := blobs[BlobKey(entryID, index)]
	if !ok {
		return nil, fmt.Errorf("entry %q blob %d: %w", entryID, index, os.ErrNotExist)
	}
	return data, nil
}
