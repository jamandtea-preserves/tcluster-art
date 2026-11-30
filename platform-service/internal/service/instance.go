// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
)

// GPUSummary holds GPU node counts, re-exported for handler use.
type GPUSummary = k8s.GPUNodeSummary

// InstanceService provides business logic for ComfyUI instance management.
type InstanceService struct {
	k8sClient   *k8s.Client
	templateDir string
}

// NewInstanceService creates a new InstanceService.
func NewInstanceService(client *k8s.Client, templateDir string) *InstanceService {
	return &InstanceService{
		k8sClient:   client,
		templateDir: templateDir,
	}
}

// List returns all ComfyUI dev instances with their status and URLs.
func (s *InstanceService) List(ctx context.Context) ([]k8s.InstanceInfo, error) {
	return s.k8sClient.ListInstances(ctx)
}

// Start starts (or creates) a ComfyUI instance for the given workspace.
func (s *InstanceService) Start(ctx context.Context, workspace string) error {
	if err := k8s.ValidateName("workspace", workspace); err != nil {
		return err
	}
	return s.k8sClient.StartInstance(ctx, workspace, s.templateDir)
}

// Stop scales a ComfyUI instance to zero replicas.
func (s *InstanceService) Stop(ctx context.Context, workspace string) error {
	if err := k8s.ValidateName("workspace", workspace); err != nil {
		return err
	}
	return s.k8sClient.StopInstance(ctx, workspace)
}

// Delete removes a stopped ComfyUI instance (deployment + service).
func (s *InstanceService) Delete(ctx context.Context, workspace string) error {
	if err := k8s.ValidateName("workspace", workspace); err != nil {
		return err
	}
	return s.k8sClient.DeleteInstance(ctx, workspace)
}

// GPUSummary returns the current GPU node capacity.
func (s *InstanceService) GPUSummary(ctx context.Context) (*GPUSummary, error) {
	return s.k8sClient.ListGPUNodes(ctx)
}

// ListEndpoints returns production workflow endpoints from the dispatcher.
func (s *InstanceService) ListEndpoints(ctx context.Context, dispatcherURL, externalAPIURL string) ([]k8s.EndpointInfo, error) {
	return k8s.ListEndpoints(ctx, dispatcherURL, externalAPIURL)
}

// GetInstanceStatus returns the status of a specific instance.
func (s *InstanceService) GetInstanceStatus(ctx context.Context, workspace string) (string, error) {
	if err := k8s.ValidateName("workspace", workspace); err != nil {
		return "", err
	}
	return s.k8sClient.GetInstanceStatus(ctx, workspace)
}

// GetInstanceURL returns the URL of a specific instance.
func (s *InstanceService) GetInstanceURL(ctx context.Context, workspace string) (string, error) {
	if err := k8s.ValidateName("workspace", workspace); err != nil {
		return "", err
	}
	return s.k8sClient.GetInstanceURL(ctx, workspace)
}
