// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type GPUNodeSummary struct {
	Total int
	Ready int
}

func (c *Client) ListGPUNodes(ctx context.Context) (*GPUNodeSummary, error) {
	// Select any node with the NVIDIA GPU Operator's auto-label — this
	// matches every node that has a detected GPU, regardless of whether
	// it's preemptible, on-demand or reserved. The reference cluster (tcluster)
	// dropped its old node.jamandtea.net/* custom labels in favor of the
	// GPU Operator and cloud-provider auto-labels.
	nodes, err := c.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: "nvidia.com/gpu.product",
	})
	if err != nil {
		return nil, err
	}

	summary := &GPUNodeSummary{Total: len(nodes.Items)}
	for _, node := range nodes.Items {
		for _, cond := range node.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				summary.Ready++
				break
			}
		}
	}
	return summary, nil
}
