// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"encoding/json"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func decodeYAML(manifest string, obj runtime.Object) error {
	jsonBytes, err := yaml.ToJSON([]byte(manifest))
	if err != nil {
		return err
	}
	return json.Unmarshal(jsonBytes, obj)
}
