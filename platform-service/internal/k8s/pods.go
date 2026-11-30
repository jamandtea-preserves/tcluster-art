// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FindTrainingPod locates the train-lora pod owned by an Argo workflow.
//
// Argo labels workflow pods with `workflows.argoproj.io/workflow=<name>`,
// and names them `<workflow>-<step>-<nodeID>`.  We look for the one whose
// name contains "-train-lora-" to distinguish it from caption / register
// pods in the same workflow.
func (c *Client) FindTrainingPod(ctx context.Context, workflowName string) (string, error) {
	if err := ValidateName("workflow", workflowName); err != nil {
		return "", err
	}
	pods, err := c.clientset.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("workflows.argoproj.io/workflow=%s", workflowName),
	})
	if err != nil {
		return "", fmt.Errorf("listing pods for workflow %s: %w", workflowName, err)
	}
	for _, p := range pods.Items {
		if strings.Contains(p.Name, "-train-lora-") {
			return p.Name, nil
		}
	}
	return "", fmt.Errorf("no train-lora pod found for workflow %s", workflowName)
}

// GetPodLogs fetches stdout+stderr from a named container in a pod.
// If tailLines > 0 only the last N lines are returned.
func (c *Client) GetPodLogs(ctx context.Context, podName, container string, tailLines int64) (string, error) {
	opts := &corev1.PodLogOptions{
		Container: container,
	}
	if tailLines > 0 {
		opts.TailLines = &tailLines
	}
	req := c.clientset.CoreV1().Pods(Namespace).GetLogs(podName, opts)
	stream, err := req.Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("opening log stream for %s: %w", podName, err)
	}
	defer stream.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, stream); err != nil {
		return "", fmt.Errorf("reading log stream for %s: %w", podName, err)
	}
	return buf.String(), nil
}
