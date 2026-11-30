// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"mime"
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

// Handler returns an http.Handler that serves the MCP protocol over
// streamable HTTP. Mount this at "/mcp" on your HTTP server.
func (s *Server) Handler() http.Handler {
	return guardCrossSite(mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			return s.mcpServer
		},
		nil,
	))
}

// guardCrossSite refuses MCP requests a web page could send from a browser.
//
// Added for publication. The pinned SDK (go-sdk v0.2.0) checks neither a
// request's Origin nor its Content-Type (GHSA-89xv-2j6f-qhc8, fixed in
// v1.4.1). With no authorization on this endpoint, a page open in the
// browser of anyone who can reach the service could POST a tool call as
// text/plain, which needs no CORS preflight. This applies the same two
// checks as the SDK fix: Go's cross-origin protection, which rejects unsafe
// cross-origin browser requests (non-browser clients such as coding agents
// send no Origin or Sec-Fetch-Site and pass), and a JSON content type on
// every POST.
func guardCrossSite(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	return cop.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
}
