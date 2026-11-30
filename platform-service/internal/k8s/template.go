// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"fmt"
	"regexp"
	"strings"
)

// templateVars holds deployment-wide values substituted into the workspace
// templates (deployment.yaml, service.yaml, pvc.yaml) alongside {WORKSPACE}.
// Keys are placeholder names without braces, e.g. "COMFYUI_IMAGE" for
// {COMFYUI_IMAGE}. Set once at startup with SetTemplateVars.
var templateVars = map[string]string{}

// SetTemplateVars sets the values substituted into workspace templates.
// Empty values are ignored, so a template that uses that placeholder fails
// to render with an error naming it.
func SetTemplateVars(vars map[string]string) {
	templateVars = vars
}

var placeholderRe = regexp.MustCompile(`\{[A-Z][A-Z0-9_]*\}`)

// renderTemplate substitutes {WORKSPACE} and the template vars into tmpl and
// returns an error if any {PLACEHOLDER} is left without a value. The
// workspace name is validated first: it is substituted as plain text into
// YAML, so an unchecked name could add fields to the manifest.
func renderTemplate(tmpl []byte, workspace string) (string, error) {
	if err := ValidateName("workspace", workspace); err != nil {
		return "", err
	}
	out := strings.ReplaceAll(string(tmpl), "{WORKSPACE}", workspace)
	for k, v := range templateVars {
		if v != "" {
			out = strings.ReplaceAll(out, "{"+k+"}", v)
		}
	}
	if m := placeholderRe.FindString(out); m != "" {
		return "", fmt.Errorf("template placeholder %s has no value; set the matching environment variable on the platform service", m)
	}
	return out, nil
}
