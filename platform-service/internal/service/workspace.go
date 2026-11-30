// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
)

// WorkspaceService provides business logic for workspace management.
type WorkspaceService struct {
	k8sClient   *k8s.Client
	templateDir string
}

// NewWorkspaceService creates a new WorkspaceService.
func NewWorkspaceService(client *k8s.Client, templateDir string) *WorkspaceService {
	return &WorkspaceService{
		k8sClient:   client,
		templateDir: templateDir,
	}
}

// List returns all workspaces with their instance status.
func (s *WorkspaceService) List(ctx context.Context) ([]k8s.WorkspaceInfo, error) {
	return s.k8sClient.ListWorkspaces(ctx)
}

// Create creates a new workspace PVC.
func (s *WorkspaceService) Create(ctx context.Context, name string) error {
	if err := k8s.ValidateName("workspace", name); err != nil {
		return err
	}
	return s.k8sClient.CreateWorkspace(ctx, name, s.templateDir)
}

// Delete removes a workspace PVC. Fails if an instance still exists.
func (s *WorkspaceService) Delete(ctx context.Context, name string) error {
	if err := k8s.ValidateName("workspace", name); err != nil {
		return err
	}
	return s.k8sClient.DeleteWorkspace(ctx, name)
}
