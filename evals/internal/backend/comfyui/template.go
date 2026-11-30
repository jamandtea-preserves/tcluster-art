// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/entry"
)

// placeholderRE matches {{name}} or {{name.N}} inside a string value.
var placeholderRE = regexp.MustCompile(`\{\{\s*([a-z_]+)(?:\.(\d+))?\s*\}\}`)

// ExpandTemplate fills an inputs template from an entry's normalized
// fields and returns the expanded inputs plus the indices of the input
// images the request must upload.
//
// Substitution rules, applied to every string value in the template:
//
//   - A value that is exactly one placeholder takes the typed value:
//     {{width}}, {{height}} and {{seed}} become numbers; {{input_image}}
//     (or {{input_image.N}}) becomes the dispatcher file placeholder
//     {"$file": "input-N.<ext>"} and the image is uploaded with the job.
//   - A placeholder inside a longer string is replaced by its text form
//     ("{{prompt}}, high detail"). {{input_image}} is not allowed there.
//
// {{seed}} uses the sweep's seed for the cell when set, otherwise the
// entry's seed. A placeholder the entry cannot fill (empty prompt, no
// size, no seed, missing input image) skips the cell with a reason, and
// an unknown placeholder name is a configuration error.
func ExpandTemplate(tmpl map[string]map[string]any, e *entry.Entry, cfg backend.Config) (map[string]map[string]any, []int, error) {
	x := expander{e: e, cfg: cfg, used: map[int]bool{}}
	out := make(map[string]map[string]any, len(tmpl))
	for node, fields := range tmpl {
		nf := make(map[string]any, len(fields))
		for k, v := range fields {
			ev, err := x.value(v)
			if err != nil {
				return nil, nil, fmt.Errorf("inputs[%s].%s: %w", node, k, err)
			}
			nf[k] = ev
		}
		out[node] = nf
	}
	used := make([]int, 0, len(x.used))
	for idx := range x.used {
		used = append(used, idx)
	}
	sort.Ints(used)
	return out, used, nil
}

// validateTemplate rejects unknown placeholder names and an embedded
// {{input_image}} before any cell runs.
func validateTemplate(tmpl map[string]map[string]any) error {
	known := map[string]bool{"prompt": true, "negative_prompt": true, "width": true, "height": true, "seed": true, "input_image": true}
	var check func(path string, v any) error
	check = func(path string, v any) error {
		switch t := v.(type) {
		case string:
			matches := placeholderRE.FindAllStringSubmatchIndex(t, -1)
			for _, m := range matches {
				name := t[m[2]:m[3]]
				if !known[name] {
					return fmt.Errorf("comfyui-jobs: params.inputs%s: unknown placeholder {{%s}}", path, name)
				}
				whole := len(matches) == 1 && m[0] == 0 && m[1] == len(t)
				if name == "input_image" && !whole {
					return fmt.Errorf("comfyui-jobs: params.inputs%s: {{input_image}} must be the whole value", path)
				}
			}
		case map[string]any:
			for k, child := range t {
				if err := check(path+"."+k, child); err != nil {
					return err
				}
			}
		case []any:
			for i, child := range t {
				if err := check(fmt.Sprintf("%s[%d]", path, i), child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for node, fields := range tmpl {
		for k, v := range fields {
			if err := check(fmt.Sprintf("[%s].%s", node, k), v); err != nil {
				return err
			}
		}
	}
	return nil
}

// UploadName is the filename an input image is uploaded under in
// template mode.
func UploadName(img backend.InputImage, idx int) string {
	ext := strings.ToLower(filepath.Ext(img.Filename))
	if ext == "" {
		ext = ".png"
	}
	return fmt.Sprintf("input-%d%s", idx, ext)
}

func uploadFile(img backend.InputImage, idx int) InputFile {
	return InputFile{Filename: UploadName(img, idx), ContentType: img.ContentType, Data: img.Bytes}
}

type expander struct {
	e    *entry.Entry
	cfg  backend.Config
	used map[int]bool
}

func (x *expander) value(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return x.str(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			ev, err := x.value(child)
			if err != nil {
				return nil, err
			}
			out[k] = ev
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			ev, err := x.value(child)
			if err != nil {
				return nil, err
			}
			out[i] = ev
		}
		return out, nil
	default:
		return v, nil
	}
}

func (x *expander) str(s string) (any, error) {
	matches := placeholderRE.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s, nil
	}
	// Whole-value placeholder: typed substitution.
	if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(s) {
		name, idx := x.parts(s, matches[0])
		return x.resolve(name, idx, true)
	}
	// Embedded placeholders: text substitution.
	var b strings.Builder
	last := 0
	for _, m := range matches {
		b.WriteString(s[last:m[0]])
		name, idx := x.parts(s, m)
		v, err := x.resolve(name, idx, false)
		if err != nil {
			return nil, err
		}
		fmt.Fprint(&b, v)
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

func (x *expander) parts(s string, m []int) (string, int) {
	name := s[m[2]:m[3]]
	idx := 0
	if m[4] >= 0 {
		idx, _ = strconv.Atoi(s[m[4]:m[5]])
	}
	return name, idx
}

func (x *expander) resolve(name string, idx int, whole bool) (any, error) {
	e := x.e
	switch name {
	case "prompt":
		if e.Prompt == "" {
			return nil, fmt.Errorf("%w: entry has no prompt for {{prompt}}", backend.ErrSkip)
		}
		return e.Prompt, nil
	case "negative_prompt":
		// An empty negative prompt is a legitimate value.
		return e.NegativePrompt, nil
	case "width":
		if e.Width <= 0 {
			return nil, fmt.Errorf("%w: entry has no width for {{width}}", backend.ErrSkip)
		}
		return e.Width, nil
	case "height":
		if e.Height <= 0 {
			return nil, fmt.Errorf("%w: entry has no height for {{height}}", backend.ErrSkip)
		}
		return e.Height, nil
	case "seed":
		seed := x.cfg.EffectiveSeed(e)
		if seed == nil {
			return nil, fmt.Errorf("%w: entry has no seed for {{seed}} (set seed on the entry or seeds in the sweep)", backend.ErrSkip)
		}
		return *seed, nil
	case "input_image":
		if !whole {
			return nil, fmt.Errorf("{{input_image}} must be the whole value, not part of a string")
		}
		if idx >= len(x.cfg.InputImages) {
			return nil, fmt.Errorf("%w: entry has no input image %d for {{input_image}}", backend.ErrSkip, idx)
		}
		x.used[idx] = true
		return map[string]any{"$file": UploadName(x.cfg.InputImages[idx], idx)}, nil
	default:
		return nil, fmt.Errorf("unknown placeholder {{%s}}", name)
	}
}
