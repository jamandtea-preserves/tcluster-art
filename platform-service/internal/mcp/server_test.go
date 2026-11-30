// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

// The pinned SDK does not check Origin or Content-Type, so guardCrossSite
// must refuse the requests a web page could send, and still let an MCP
// client through.
func TestHandlerRefusesCrossSiteRequests(t *testing.T) {
	s := NewServer(nil, nil, nil, nil, nil, nil, "http://dispatcher", "https://example.com", t.TempDir(), false)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	post := func(contentType string, headers map[string]string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(initBody))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// What a malicious page can send without a CORS preflight.
	if got := post("text/plain", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}); got != http.StatusForbidden {
		t.Errorf("cross-site text/plain POST: got %d, want 403", got)
	}
	// A cross-site request is refused even with a JSON content type.
	if got := post("application/json", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}); got != http.StatusForbidden {
		t.Errorf("cross-site JSON POST: got %d, want 403", got)
	}
	// A non-JSON POST without browser headers is refused too.
	if got := post("text/plain", nil); got != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain POST: got %d, want 415", got)
	}
	// A coding agent: no Origin, JSON body.
	if got := post("application/json", nil); got != http.StatusOK {
		t.Errorf("agent POST: got %d, want 200", got)
	}
	// Same-origin browser request (the platform's own UI).
	if got := post("application/json; charset=utf-8", map[string]string{"Sec-Fetch-Site": "same-origin"}); got != http.StatusOK {
		t.Errorf("same-origin POST: got %d, want 200", got)
	}
}

// A real MCP client over streamable HTTP still works through the guard.
func TestHandlerServesMCPClient(t *testing.T) {
	s := NewServer(nil, nil, nil, nil, nil, nil, "http://dispatcher", "https://example.com", t.TempDir(), false)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, mcp.NewStreamableClientTransport(srv.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 25 {
		t.Errorf("got %d tools, want 25", len(res.Tools))
	}
}
