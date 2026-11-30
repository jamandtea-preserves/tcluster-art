// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"strings"
	"testing"
)

func TestRenderTemplate(t *testing.T) {
	SetTemplateVars(map[string]string{"COMFYUI_IMAGE": "example.com/comfyui:v1", "STORAGE_CLASS": ""})
	defer SetTemplateVars(map[string]string{})

	out, err := renderTemplate([]byte("name: comfyui-{WORKSPACE}\nimage: {COMFYUI_IMAGE}\n"), "alice")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != "name: comfyui-alice\nimage: example.com/comfyui:v1\n" {
		t.Errorf("unexpected render: %q", out)
	}

	_, err = renderTemplate([]byte("storageClassName: {STORAGE_CLASS}\n"), "alice")
	if err == nil || !strings.Contains(err.Error(), "{STORAGE_CLASS}") {
		t.Errorf("expected an error naming {STORAGE_CLASS}, got %v", err)
	}
}
