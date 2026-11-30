// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolNames(t *testing.T, enableDeploy bool) map[string]bool {
	t.Helper()
	ctx := context.Background()
	s := NewServer(nil, nil, nil, nil, nil, nil, "http://dispatcher", "https://example.com", t.TempDir(), enableDeploy)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.mcpServer.Connect(ctx, st); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
	}
	return names
}

// deploy_workflow pushes to the GitOps repository with a write token, so it
// must only be offered when the operator turns it on.
func TestDeployWorkflowIsOptIn(t *testing.T) {
	off := toolNames(t, false)
	if off["deploy_workflow"] || off["deploy_workflow_status"] {
		t.Error("deploy_workflow tools registered without ENABLE_DEPLOY_WORKFLOW")
	}
	if !off["list_workspaces"] {
		t.Error("expected the other tools to be registered")
	}
	on := toolNames(t, true)
	if !on["deploy_workflow"] || !on["deploy_workflow_status"] {
		t.Error("deploy_workflow tools missing with ENABLE_DEPLOY_WORKFLOW")
	}
}
