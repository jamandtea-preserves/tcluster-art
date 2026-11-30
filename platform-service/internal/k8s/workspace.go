// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type WorkspaceInfo struct {
	Name        string
	Created     string
	HasInstance bool
}

func (c *Client) ListWorkspaces(ctx context.Context) ([]WorkspaceInfo, error) {
	pvcs, err := c.clientset.CoreV1().PersistentVolumeClaims(Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelType + "=workspace",
	})
	if err != nil {
		return nil, err
	}

	// Check which workspaces have running instances
	deployments, err := c.clientset.AppsV1().Deployments(Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelApp + "=" + AppName + "," + LabelType + "=dev",
	})
	if err != nil {
		return nil, err
	}

	instanceSet := make(map[string]bool)
	for _, d := range deployments.Items {
		if ws, ok := d.Labels[LabelWorkspace]; ok {
			instanceSet[ws] = true
		}
	}

	var workspaces []WorkspaceInfo
	for _, pvc := range pvcs.Items {
		ws := pvc.Labels[LabelWorkspace]
		workspaces = append(workspaces, WorkspaceInfo{
			Name:        ws,
			Created:     pvc.CreationTimestamp.Format("2006-01-02T15:04:05Z"),
			HasInstance: instanceSet[ws],
		})
	}
	return workspaces, nil
}

func (c *Client) CreateWorkspace(ctx context.Context, name, templateDir string) error {
	tmpl, err := os.ReadFile(templateDir + "/pvc.yaml")
	if err != nil {
		return fmt.Errorf("reading pvc template: %w", err)
	}

	manifest, err := renderTemplate(tmpl, name)
	if err != nil {
		return fmt.Errorf("rendering pvc template: %w", err)
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := decodeYAML(manifest, pvc); err != nil {
		return fmt.Errorf("decoding pvc template: %w", err)
	}

	_, err = c.clientset.CoreV1().PersistentVolumeClaims(Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	return err
}

func (c *Client) DeleteWorkspace(ctx context.Context, name string) error {
	// Check no deployment exists
	deployName := "comfyui-" + name
	_, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
	if err == nil {
		return fmt.Errorf("cannot delete workspace %q: instance still exists, stop it first", name)
	}

	pvcName := "workspace-" + name
	return c.clientset.CoreV1().PersistentVolumeClaims(Namespace).Delete(ctx, pvcName, metav1.DeleteOptions{})
}
