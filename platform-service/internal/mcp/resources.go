// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"text/template"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/service"
)

// guideData holds the dynamic data injected into the platform guide template.
type guideData struct {
	Models     []service.BaseModel
	Instances  []k8s.InstanceInfo
	GPUSummary *k8s.GPUNodeSummary
	Endpoints  []k8s.EndpointInfo
	LoRAs      []service.LoRASummary
}

// registerResources registers all MCP resources on the server.
func (s *Server) registerResources() {
	s.registerGuideResource()
	s.registerOpenAPIResource()
	s.registerInstanceResource()
}

// registerGuideResource registers the comfyui://guide resource that serves the
// platform guide with live data injected.
func (s *Server) registerGuideResource() {
	s.mcpServer.AddResource(&mcp.Resource{
		URI:         "comfyui://guide",
		Name:        "tcluster-art Platform Guide",
		Description: "Comprehensive guide for working with tcluster-art, a self-hosted ComfyUI platform, including instance management, workflow development, LoRA training, and deployment.",
		MIMEType:    "text/markdown",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
		// Load the template
		tmplPath := s.resourceDir + "/platform-guide.md"
		tmplContent, err := os.ReadFile(tmplPath)
		if err != nil {
			return nil, fmt.Errorf("reading platform guide template: %w", err)
		}

		// Gather live data
		data := guideData{}

		if models, err := s.modelService.ListBaseModels(ctx); err == nil {
			data.Models = models
		}
		if instances, err := s.instanceService.List(ctx); err == nil {
			data.Instances = instances
		}
		if summary, err := s.instanceService.GPUSummary(ctx); err == nil {
			data.GPUSummary = summary
		}
		if endpoints, err := s.instanceService.ListEndpoints(ctx, s.dispatcherURL, s.externalAPIURL); err == nil {
			data.Endpoints = endpoints
		}
		if loras, err := s.loraService.List(ctx); err == nil {
			data.LoRAs = loras
		}

		// Render the template
		tmpl, err := template.New("guide").Parse(string(tmplContent))
		if err != nil {
			return nil, fmt.Errorf("parsing platform guide template: %w", err)
		}

		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("rendering platform guide: %w", err)
		}

		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      "comfyui://guide",
					MIMEType: "text/markdown",
					Text:     buf.String(),
				},
			},
		}, nil
	})
}

// registerOpenAPIResource serves the embedded ComfyUI OpenAPI spec.
func (s *Server) registerOpenAPIResource() {
	s.mcpServer.AddResource(&mcp.Resource{
		URI:         "comfyui://openapi",
		Name:        "ComfyUI HTTP API (unofficial OpenAPI description)",
		Description: "Unofficial OpenAPI 3.1 description of the ComfyUI v0.16.3 HTTP API (not from Comfy Org). Use this to understand ComfyUI's HTTP API for submitting workflows, fetching results, listing models, and more.",
		MIMEType:    "application/yaml",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
		specPath := s.resourceDir + "/comfyui-openapi.yaml"
		content, err := os.ReadFile(specPath)
		if err != nil {
			return nil, fmt.Errorf("reading OpenAPI spec: %w", err)
		}

		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      "comfyui://openapi",
					MIMEType: "application/yaml",
					Text:     string(content),
				},
			},
		}, nil
	})
}

// registerInstanceResource registers the comfyui://instance/{workspace} resource template.
func (s *Server) registerInstanceResource() {
	s.mcpServer.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "comfyui://instance/{workspace}",
		Name:        "ComfyUI Instance",
		Description: "Get the URL, status, and connection details for a specific ComfyUI instance. Use this as the entry point to interact with a running instance.",
		MIMEType:    "text/markdown",
	}, func(ctx context.Context, ss *mcp.ServerSession, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
		// Extract workspace from the URI
		uri := params.URI
		workspace := strings.TrimPrefix(uri, "comfyui://instance/")
		if workspace == "" || workspace == uri {
			return nil, fmt.Errorf("invalid instance URI: %s", uri)
		}

		status, err := s.instanceService.GetInstanceStatus(ctx, workspace)
		if err != nil {
			return nil, fmt.Errorf("getting instance status: %w", err)
		}

		url, _ := s.instanceService.GetInstanceURL(ctx, workspace)

		var sb strings.Builder
		fmt.Fprintf(&sb, "# ComfyUI Instance: %s\n\n", workspace)
		fmt.Fprintf(&sb, "**Status**: %s\n", status)

		if url != "" {
			fmt.Fprintf(&sb, "**URL**: %s\n\n", url)
			fmt.Fprintf(&sb, "## Quick Start\n\n")
			fmt.Fprintf(&sb, "This instance is a full ComfyUI server. You can interact with it directly via HTTP.\n\n")
			fmt.Fprintf(&sb, "Key endpoints:\n")
			fmt.Fprintf(&sb, "- `GET %s/object_info` - Discover all available node types\n", url)
			fmt.Fprintf(&sb, "- `GET %s/models/checkpoints` - List available model checkpoints\n", url)
			fmt.Fprintf(&sb, "- `GET %s/models/loras` - List available LoRA models\n", url)
			fmt.Fprintf(&sb, "- `POST %s/prompt` - Submit a workflow for execution\n", url)
			fmt.Fprintf(&sb, "- `GET %s/history/{prompt_id}` - Get execution results\n", url)
			fmt.Fprintf(&sb, "- `GET %s/view?filename=...&type=output` - Retrieve output images\n\n", url)
			fmt.Fprintf(&sb, "For the complete API reference, read the `comfyui://openapi` resource.\n")
		} else {
			fmt.Fprintf(&sb, "\nThe instance is %s. ", status)
			if status == "stopped" {
				fmt.Fprintf(&sb, "Use the `start_instance` tool to start it.\n")
			} else {
				fmt.Fprintf(&sb, "Wait for it to become ready.\n")
			}
		}

		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      uri,
					MIMEType: "text/markdown",
					Text:     sb.String(),
				},
			},
		}, nil
	})
}
