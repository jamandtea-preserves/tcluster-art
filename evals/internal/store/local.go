// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
	"gopkg.in/yaml.v3"
)

// LocalSetStore implements SetStore on the local filesystem.
//
// Layout:
//
//	<root>/<set-id>/
//	  manifest.yaml
//	  entries/<entry-id>/
//	    entry.yaml
//	    reference/<index>.png
//	    input/<index><ext>
type LocalSetStore struct {
	root string // e.g., ./work/eval-sets
}

// NewLocalSetStore creates a store rooted at the given directory.
func NewLocalSetStore(root string) *LocalSetStore {
	return &LocalSetStore{root: root}
}

// Root returns the store's base directory.
func (s *LocalSetStore) Root() string { return s.root }

// HasSet reports whether a set with this ID exists in the store.
func (s *LocalSetStore) HasSet(id string) bool {
	_, err := os.Stat(filepath.Join(s.root, id, "manifest.yaml"))
	return err == nil
}

func (s *LocalSetStore) WriteSet(set *entry.EvalSet, entries []entry.Entry, references, inputs map[string][]byte) error {
	setDir := filepath.Join(s.root, set.ID)

	for i := range entries {
		e := entries[i]
		entryRel := filepath.ToSlash(filepath.Join("entries", e.ID))
		entryDir := filepath.Join(setDir, "entries", e.ID)

		for j := range e.ReferenceOutputs {
			idx := e.ReferenceOutputs[j].Index
			data, ok := references[BlobKey(e.ID, idx)]
			if !ok {
				continue
			}
			rel := fmt.Sprintf("reference/%d.png", idx)
			if err := writeFile(filepath.Join(entryDir, rel), data); err != nil {
				return fmt.Errorf("write reference %s/%d: %w", e.ID, idx, err)
			}
			e.ReferenceOutputs[j].LocalPath = entryRel + "/" + rel
		}

		for idx := range e.InputImages {
			data, ok := inputs[BlobKey(e.ID, idx)]
			if !ok {
				continue
			}
			rel := fmt.Sprintf("input/%d%s", idx, imageExt(e.InputImages[idx].Filename))
			if err := writeFile(filepath.Join(entryDir, rel), data); err != nil {
				return fmt.Errorf("write input %s/%d: %w", e.ID, idx, err)
			}
			e.InputImages[idx].LocalPath = entryRel + "/" + rel
		}

		if err := writeYAML(filepath.Join(entryDir, "entry.yaml"), &e); err != nil {
			return fmt.Errorf("write entry %s: %w", e.ID, err)
		}
	}

	if err := writeYAML(filepath.Join(setDir, "manifest.yaml"), set); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

func (s *LocalSetStore) ReadSet(id string) (*entry.EvalSet, error) {
	var set entry.EvalSet
	if err := readYAML(filepath.Join(s.root, id, "manifest.yaml"), &set); err != nil {
		return nil, err
	}
	return &set, nil
}

func (s *LocalSetStore) ReadEntry(setID, entryID string) (*entry.Entry, error) {
	var e entry.Entry
	if err := readYAML(filepath.Join(s.root, setID, "entries", entryID, "entry.yaml"), &e); err != nil {
		return nil, err
	}
	return &e, nil
}

func (s *LocalSetStore) ReadReference(setID, entryID string, index int) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.root, setID, "entries", entryID, "reference", fmt.Sprintf("%d.png", index)))
}

func (s *LocalSetStore) ReadInputImage(setID, entryID string, index int) ([]byte, error) {
	e, err := s.ReadEntry(setID, entryID)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= len(e.InputImages) || e.InputImages[index].LocalPath == "" {
		return nil, fmt.Errorf("entry %s input %d: %w", entryID, index, os.ErrNotExist)
	}
	return os.ReadFile(filepath.Join(s.root, setID, filepath.FromSlash(e.InputImages[index].LocalPath)))
}

func (s *LocalSetStore) ListSets() ([]string, error) {
	return listDirs(s.root)
}

// imageExt returns the lower-cased extension of name, or ".png" when it
// has none.
func imageExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		return ".png"
	}
	return ext
}

// helpers

func writeYAML(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(path, data)
}

func readYAML(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, v)
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func listDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}
