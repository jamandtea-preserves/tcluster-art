// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package jobworker

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSubstitutePlaceholders_basic(t *testing.T) {
	inputs := json.RawMessage(`{
		"image": {"$file": "photo.png"},
		"strength": 0.8
	}`)
	fileMap := map[string]string{
		"photo.png": "/data/uploads/abc123-photo.png",
	}

	got, err := SubstitutePlaceholders(inputs, fileMap)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result["image"] != "/data/uploads/abc123-photo.png" {
		t.Errorf("image = %v, want /data/uploads/abc123-photo.png", result["image"])
	}
	if result["strength"] != 0.8 {
		t.Errorf("strength = %v, want 0.8", result["strength"])
	}
}

func TestSubstitutePlaceholders_nested(t *testing.T) {
	inputs := json.RawMessage(`{
		"node": {
			"inputs": {
				"image": {"$file": "a.png"},
				"mask":  {"$file": "b.png"}
			}
		},
		"list": [{"$file": "c.png"}, "keep"]
	}`)
	fileMap := map[string]string{
		"a.png": "stored-a",
		"b.png": "stored-b",
		"c.png": "stored-c",
	}

	got, err := SubstitutePlaceholders(inputs, fileMap)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	node := result["node"].(map[string]any)["inputs"].(map[string]any)
	if node["image"] != "stored-a" {
		t.Errorf("node.inputs.image = %v, want stored-a", node["image"])
	}
	if node["mask"] != "stored-b" {
		t.Errorf("node.inputs.mask = %v, want stored-b", node["mask"])
	}

	list := result["list"].([]any)
	if list[0] != "stored-c" {
		t.Errorf("list[0] = %v, want stored-c", list[0])
	}
	if list[1] != "keep" {
		t.Errorf("list[1] = %v, want keep", list[1])
	}
}

func TestSubstitutePlaceholders_missingFile(t *testing.T) {
	inputs := json.RawMessage(`{"img": {"$file": "missing.png"}}`)
	_, err := SubstitutePlaceholders(inputs, map[string]string{})
	if err == nil {
		t.Fatal("expected error for missing file reference")
	}
	if !strings.Contains(err.Error(), "missing.png") {
		t.Errorf("error should mention the filename, got: %v", err)
	}
}

func TestSubstitutePlaceholders_notAPlaceholder(t *testing.T) {
	// A map with "$file" plus other keys is NOT a placeholder — it should
	// be left as a regular object (recursing into values).
	inputs := json.RawMessage(`{"obj": {"$file": "x.png", "extra": 1}}`)
	fileMap := map[string]string{"x.png": "stored-x"}

	got, err := SubstitutePlaceholders(inputs, fileMap)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	obj := result["obj"].(map[string]any)
	// "$file" value should still be the original string (not substituted)
	if obj["$file"] != "x.png" {
		t.Errorf("$file value = %v, want x.png", obj["$file"])
	}
	if obj["extra"] != float64(1) {
		t.Errorf("extra = %v, want 1", obj["extra"])
	}
}

func TestSubstitutePlaceholders_invalidJSON(t *testing.T) {
	_, err := SubstitutePlaceholders(json.RawMessage(`not json`), nil)
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestScanFilePlaceholders_basic(t *testing.T) {
	inputs := json.RawMessage(`{
		"a": {"$file": "one.png"},
		"b": {"$file": "two.png"},
		"nested": {"inner": {"$file": "three.png"}},
		"list": [{"$file": "four.png"}],
		"plain": "hello"
	}`)

	names, err := ScanFilePlaceholders(inputs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := map[string]bool{
		"one.png":   true,
		"two.png":   true,
		"three.png": true,
		"four.png":  true,
	}
	if len(names) != len(want) {
		t.Fatalf("got %d names, want %d: %v", len(names), len(want), names)
	}
	for _, n := range names {
		if !want[n] {
			t.Errorf("unexpected name: %s", n)
		}
	}
}

func TestScanFilePlaceholders_noPlaceholders(t *testing.T) {
	inputs := json.RawMessage(`{"key": "value", "num": 42}`)
	names, err := ScanFilePlaceholders(inputs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(names) != 0 {
		t.Errorf("expected empty slice, got %v", names)
	}
}

// --- hostFromPoolURL ---------------------------------------------------------
//
// Regression coverage for the bug where worker.go stored a full URL
// ("http://10.0.3.4:8188") into the job's pod_ip field, which a downstream
// handler then re-wrapped as "http://http://10.0.3.4:8188:8188", leading to
// DNS lookups of the host "http" and BadGateway responses.

func TestHostFromPoolURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "ipv4 with scheme and port",
			in:   "http://10.0.162.121:8188",
			want: "10.0.162.121",
		},
		{
			name: "cluster-local service DNS",
			in:   "http://cfy-sdxl.comfyui.svc.cluster.local:8188",
			want: "cfy-sdxl.comfyui.svc.cluster.local",
		},
		{
			name: "no port",
			in:   "http://10.0.162.121",
			want: "10.0.162.121",
		},
		{
			name: "bare IP passthrough",
			in:   "10.0.162.121",
			want: "10.0.162.121",
		},
		{
			name: "empty string",
			in:   "",
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := hostFromPoolURL(tc.in)
			if got != tc.want {
				t.Errorf("hostFromPoolURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
