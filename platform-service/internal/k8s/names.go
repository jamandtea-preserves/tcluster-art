// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"fmt"
	"regexp"
)

// nameRe is an RFC 1123 DNS label: lowercase letters, digits and hyphens,
// starting and ending with a letter or digit, at most 63 characters.
var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateName checks a caller-supplied name (a workspace, a workflow, an
// Argo Workflow) before it is used in a manifest, a label selector, a file
// path or a git commit. kind names the value in the error message.
//
// Names are substituted into YAML templates and selectors as plain text, so
// this check is what keeps a name from adding fields or selector terms. Call
// it at every entry point, and again where the name is used.
func ValidateName(kind, name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid %s name %q: use lowercase letters, digits and hyphens, starting and ending with a letter or digit, at most 63 characters", kind, name)
	}
	return nil
}
