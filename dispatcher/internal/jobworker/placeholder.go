// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package jobworker

import (
	"encoding/json"
	"fmt"
)

// SubstitutePlaceholders walks the inputs JSON tree and replaces any
// {"$file": "filename.png"} object with the corresponding stored filename
// from fileMap. Returns error if a $file reference has no match in fileMap.
func SubstitutePlaceholders(inputs json.RawMessage, fileMap map[string]string) (json.RawMessage, error) {
	var v any
	if err := json.Unmarshal(inputs, &v); err != nil {
		return nil, fmt.Errorf("unmarshal inputs: %w", err)
	}
	result, err := substituteWalk(v, fileMap)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("marshal inputs: %w", err)
	}
	return out, nil
}

// ScanFilePlaceholders finds all $file references in the inputs JSON without
// modifying it. Returns the set of referenced filenames.
func ScanFilePlaceholders(inputs json.RawMessage) ([]string, error) {
	var v any
	if err := json.Unmarshal(inputs, &v); err != nil {
		return nil, fmt.Errorf("unmarshal inputs: %w", err)
	}
	var names []string
	scanWalk(v, &names)
	return names, nil
}

// substituteWalk recursively walks the parsed JSON value and replaces $file
// placeholder objects with their mapped filenames.
func substituteWalk(v any, fileMap map[string]string) (any, error) {
	switch val := v.(type) {
	case map[string]any:
		// Check for a $file placeholder: exactly one key "$file" with a
		// string value.
		if len(val) == 1 {
			if ref, ok := val["$file"]; ok {
				if name, ok := ref.(string); ok {
					mapped, found := fileMap[name]
					if !found {
						return nil, fmt.Errorf("$file reference %q not found in uploaded files", name)
					}
					return mapped, nil
				}
			}
		}
		// Not a placeholder — recurse into values.
		for k, child := range val {
			replaced, err := substituteWalk(child, fileMap)
			if err != nil {
				return nil, err
			}
			val[k] = replaced
		}
		return val, nil

	case []any:
		for i, child := range val {
			replaced, err := substituteWalk(child, fileMap)
			if err != nil {
				return nil, err
			}
			val[i] = replaced
		}
		return val, nil

	default:
		return v, nil
	}
}

// scanWalk recursively walks the parsed JSON value collecting all $file
// reference filenames.
func scanWalk(v any, names *[]string) {
	switch val := v.(type) {
	case map[string]any:
		if len(val) == 1 {
			if ref, ok := val["$file"]; ok {
				if name, ok := ref.(string); ok {
					*names = append(*names, name)
					return
				}
			}
		}
		for _, child := range val {
			scanWalk(child, names)
		}

	case []any:
		for _, child := range val {
			scanWalk(child, names)
		}
	}
}
