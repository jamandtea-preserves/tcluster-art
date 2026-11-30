// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	valid := []string{"a", "alice", "t2i-qwen", "edit-qwen-v2", "0", strings.Repeat("a", 63)}
	for _, n := range valid {
		if err := ValidateName("workspace", n); err != nil {
			t.Errorf("ValidateName(%q) = %v, want nil", n, err)
		}
	}
	invalid := []string{
		"", "-a", "a-", "Alice", "a_b", "a.b", "../x", "a/b", strings.Repeat("a", 64),
		"a\nspec: {}", "x'; touch /tmp/p; '", "a,b!=c", "a b",
	}
	for _, n := range invalid {
		if err := ValidateName("workspace", n); err == nil {
			t.Errorf("ValidateName(%q) = nil, want an error", n)
		}
	}
}

// A workspace name is substituted into YAML as plain text; one with a
// newline could add fields to the manifest.
func TestRenderTemplateRejectsInjectedName(t *testing.T) {
	tmpl := []byte("metadata:\n  name: comfyui-{WORKSPACE}\n")
	for _, n := range []string{"x\n  namespace: kube-system", "x: y", "../x"} {
		if _, err := renderTemplate(tmpl, n); err == nil {
			t.Errorf("renderTemplate accepted workspace %q", n)
		}
	}
}
