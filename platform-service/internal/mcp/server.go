// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/service"
)

// Server wraps the MCP server and its service dependencies.
type Server struct {
	mcpServer        *mcp.Server
	instanceService  *service.InstanceService
	workspaceService *service.WorkspaceService
	datasetService   *service.DatasetService
	trainingService  *service.TrainingService
	loraService      *service.LoRAService
	modelService     *service.ModelService
	dispatcherURL    string
	externalAPIURL   string
	resourceDir      string

	// enableDeployWorkflow registers the deploy_workflow tools, which commit
	// and push to the GitOps repository with a write token. Off by default.
	enableDeployWorkflow bool
}

// NewServer creates and configures the MCP server with all tools and resources.
func NewServer(
	instanceSvc *service.InstanceService,
	workspaceSvc *service.WorkspaceService,
	datasetSvc *service.DatasetService,
	trainingSvc *service.TrainingService,
	loraSvc *service.LoRAService,
	modelSvc *service.ModelService,
	dispatcherURL string,
	externalAPIURL string,
	resourceDir string,
	enableDeployWorkflow bool,
) *Server {
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "comfyui-platform",
		Version: "v1.0.0",
	}, nil)

	s := &Server{
		mcpServer:        mcpServer,
		instanceService:  instanceSvc,
		workspaceService: workspaceSvc,
		datasetService:   datasetSvc,
		trainingService:  trainingSvc,
		loraService:      loraSvc,
		modelService:     modelSvc,
		dispatcherURL:    dispatcherURL,
		externalAPIURL:   externalAPIURL,
		resourceDir:      resourceDir,

		enableDeployWorkflow: enableDeployWorkflow,
	}

	s.registerTools()
	s.registerResources()

	return s
}

// Handler returns an http.Handler that serves the MCP protocol over SSE.
// Mount this at "/mcp" on your HTTP server.
func (s *Server) Handler() http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			return s.mcpServer
		},
		nil,
	)
}
