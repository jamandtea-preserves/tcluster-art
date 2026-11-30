// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/argo"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/handlers"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
	mcpserver "github.com/jamandtea-preserves/tcluster-art/platform-service/internal/mcp"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/mlflow"
	s3client "github.com/jamandtea-preserves/tcluster-art/platform-service/internal/s3"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/service"
)

func main() {
	ctx := context.Background()

	// Parse environment variables. S3_BUCKET and EXTERNAL_API_URL are
	// required; the rest have in-cluster defaults.
	templateDir := envOrDefault("TEMPLATE_DIR", "/app/templates")
	staticDir := envOrDefault("STATIC_DIR", "/app/ui/dist")
	modelsDir := envOrDefault("MODELS_DIR", "/models/checkpoints")
	modelsRoot := envOrDefault("MODELS_ROOT", "/models")
	s3Bucket := requireEnv("S3_BUCKET")
	argoNamespace := envOrDefault("ARGO_NAMESPACE", "argo")
	dispatcherURL := envOrDefault("DISPATCHER_URL", "http://comfyui-dispatcher:80")
	externalAPIURL := requireEnv("EXTERNAL_API_URL")
	resourceDir := envOrDefault("RESOURCE_DIR", "/app/resources")
	// ENABLE_DEPLOY_WORKFLOW=true offers the MCP deploy_workflow tool, which
	// runs an Argo Workflow that pushes to your GitOps repository with a
	// write token. Off by default; see docs/deploying.md.
	enableDeployWorkflow := os.Getenv("ENABLE_DEPLOY_WORKFLOW") == "true"
	mlflowTrackingURI := os.Getenv("MLFLOW_TRACKING_URI")
	mlflowUIURL := os.Getenv("MLFLOW_UI_URL")
	// STORAGE_CLASS: a ReadWriteMany-capable StorageClass for the shared
	// models PVC (created at startup if missing; empty = cluster default)
	// and for workspace volumes ({STORAGE_CLASS} in templates/pvc.yaml).
	storageClass := os.Getenv("STORAGE_CLASS")
	sharedModelsSize := envOrDefault("SHARED_MODELS_SIZE", "200Gi")
	// COMFYUI_IMAGE: the ComfyUI image for dev instances
	// ({COMFYUI_IMAGE} in templates/deployment.yaml).
	k8s.SetTemplateVars(map[string]string{
		"COMFYUI_IMAGE": os.Getenv("COMFYUI_IMAGE"),
		"STORAGE_CLASS": storageClass,
	})

	// Initialize Kubernetes client
	k8sClient, err := k8s.NewClient()
	if err != nil {
		log.Fatalf("Failed to create k8s client: %v", err)
	}

	// Initialize S3 client
	s3c, err := s3client.NewClient(ctx, s3Bucket)
	if err != nil {
		log.Fatalf("Failed to create S3 client: %v", err)
	}

	// Initialize Argo client
	argoClient, err := argo.NewClient(argoNamespace)
	if err != nil {
		log.Fatalf("Failed to create Argo client: %v", err)
	}

	// Ensure shared models PVC exists (create if missing)
	if err := k8sClient.EnsureSharedModelsPVC(ctx, storageClass, sharedModelsSize); err != nil {
		log.Printf("Warning: failed to ensure shared models PVC: %v", err)
	}

	// MLflow HTTP client — optional. If MLFLOW_TRACKING_URI is unset,
	// training_metrics will return a friendly "not configured" error but
	// the rest of the service keeps working.
	mlflowClient := mlflow.NewClient(mlflowTrackingURI)
	if mlflowTrackingURI == "" {
		log.Printf("MLFLOW_TRACKING_URI not set; training_metrics MCP tool will be disabled")
	}

	// Create services
	instanceSvc := service.NewInstanceService(k8sClient, templateDir)
	workspaceSvc := service.NewWorkspaceService(k8sClient, templateDir)
	datasetSvc := service.NewDatasetService(s3c, argoClient)
	trainingSvc := service.NewTrainingService(argoClient, s3c, mlflowClient, k8sClient, mlflowUIURL)
	loraSvc := service.NewLoRAService(mlflowClient, s3c, mlflowUIURL)
	modelSvc := service.NewModelService(modelsDir, modelsRoot, argoClient)

	// Create and register REST API handlers
	api := handlers.NewAPI(
		instanceSvc, workspaceSvc, datasetSvc, trainingSvc, loraSvc, modelSvc,
		k8sClient, dispatcherURL, externalAPIURL, mlflowTrackingURI,
	)

	mux := http.NewServeMux()
	api.RegisterRoutes(mux)

	// Create and mount MCP server
	mcpSrv := mcpserver.NewServer(
		instanceSvc, workspaceSvc, datasetSvc, trainingSvc, loraSvc, modelSvc,
		dispatcherURL, externalAPIURL, resourceDir, enableDeployWorkflow,
	)
	mux.Handle("/mcp", mcpSrv.Handler())

	// Serve static UI files
	mux.Handle("/", http.FileServer(http.Dir(staticDir)))

	addr := ":8090"
	log.Printf("Platform service listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, rootHandler(mux)))
}

// rootHandler refuses unsafe cross-origin browser requests to every route.
//
// Added for publication. The service has no authentication, and its REST
// handlers decode a request body whatever its Content-Type, so a web page
// open in the browser of anyone who can reach the service could POST to them
// (start instances, delete workspaces) without a CORS preflight. The web UI
// is served from the same origin, and API clients and coding agents send no
// Origin or Sec-Fetch-Site header, so both still pass.
func rootHandler(mux http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(mux)
}

// requireEnv returns the value of a required environment variable and exits
// if it is unset. Deployment-specific values have no built-in defaults.
func requireEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("required environment variable %s is not set", key)
	}
	return v
}

func envOrDefault(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
