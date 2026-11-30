// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/k8s"
	"github.com/jamandtea-preserves/tcluster-art/platform-service/internal/service"
)

// validName writes a 400 and returns false if name is not a valid workspace
// or workflow name. The service and k8s layers check again; this gives REST
// callers a clear 400 instead of a 500.
func validName(w http.ResponseWriter, kind, name string) bool {
	if err := k8s.ValidateName(kind, name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// dispatcherOutputURLRe matches the dispatcher's native output URL form
// ("/workflows/{name}/output/") so we can rewrite it to our proxy path
// ("/api/dispatcher/output/{name}/") without accidentally rewriting any
// other "/workflows/" substring (e.g. a filename that itself contains
// "/workflows/", or an unrelated path segment deeper in the body).
//
// A naive strings.ReplaceAll("/workflows/", "/api/dispatcher/output/")
// produced "/api/dispatcher/output/{name}/output/{filename}" which, when
// loaded by the browser, matched our output route with the filename
// path-value set to "output/{filename}" — causing the dispatcher to
// request "output/{filename}" from ComfyUI's /view endpoint, which 404s.
var dispatcherOutputURLRe = regexp.MustCompile(`/workflows/([^/"]+)/output/`)

// rewriteDispatcherOutputURLs rewrites dispatcher output URLs embedded in
// a JSON response body so the browser fetches them through the platform
// service proxy instead of talking to the dispatcher directly.
func rewriteDispatcherOutputURLs(body []byte) []byte {
	return dispatcherOutputURLRe.ReplaceAll(body, []byte("/api/dispatcher/output/$1/"))
}

// API holds all service dependencies and registers HTTP routes.
type API struct {
	instanceService   *service.InstanceService
	workspaceService  *service.WorkspaceService
	datasetService    *service.DatasetService
	trainingService   *service.TrainingService
	loraService       *service.LoRAService
	modelService      *service.ModelService
	k8sClient         *k8s.Client
	dispatcherURL     string
	externalAPIURL    string
	mlflowTrackingURI string
}

// NewAPI creates a new API handler with all service dependencies.
func NewAPI(
	instanceSvc *service.InstanceService,
	workspaceSvc *service.WorkspaceService,
	datasetSvc *service.DatasetService,
	trainingSvc *service.TrainingService,
	loraSvc *service.LoRAService,
	modelSvc *service.ModelService,
	k8sClient *k8s.Client,
	dispatcherURL string,
	externalAPIURL string,
	mlflowTrackingURI string,
) *API {
	return &API{
		instanceService:   instanceSvc,
		workspaceService:  workspaceSvc,
		datasetService:    datasetSvc,
		trainingService:   trainingSvc,
		loraService:       loraSvc,
		modelService:      modelSvc,
		k8sClient:         k8sClient,
		dispatcherURL:     dispatcherURL,
		externalAPIURL:    externalAPIURL,
		mlflowTrackingURI: strings.TrimRight(mlflowTrackingURI, "/"),
	}
}

// RegisterRoutes registers all REST API routes on the given mux.
func (a *API) RegisterRoutes(mux *http.ServeMux) {
	// Workspace routes
	mux.HandleFunc("GET /api/workspaces", a.listWorkspaces)
	mux.HandleFunc("POST /api/workspaces", a.createWorkspace)
	mux.HandleFunc("DELETE /api/workspaces/{name}", a.deleteWorkspace)

	// Instance routes
	mux.HandleFunc("GET /api/instances", a.listInstances)
	mux.HandleFunc("POST /api/instances/{workspace}/start", a.startInstance)
	mux.HandleFunc("POST /api/instances/{workspace}/stop", a.stopInstance)
	mux.HandleFunc("DELETE /api/instances/{workspace}", a.deleteInstance)

	// GPU and endpoints
	mux.HandleFunc("GET /api/nodes/gpu-summary", a.gpuNodeSummary)
	mux.HandleFunc("GET /api/endpoints", a.listEndpoints)

	// Dispatcher proxy routes (workflows tab)
	mux.HandleFunc("GET /api/dispatcher/pools", a.dispatcherPools)
	mux.HandleFunc("GET /api/dispatcher/workflow/{name}/meta", a.dispatcherWorkflowMeta)
	mux.HandleFunc("POST /api/dispatcher/generate", a.dispatcherGenerate)
	mux.HandleFunc("POST /api/dispatcher/edit", a.dispatcherEdit)
	mux.HandleFunc("GET /api/dispatcher/output/{name}/{filename...}", a.dispatcherOutput)
	mux.HandleFunc("POST /api/input-images/upload", a.uploadInputImage)
	mux.HandleFunc("GET /api/input-images", a.listInputImages)

	// Dataset routes
	mux.HandleFunc("POST /api/datasets", a.createDataset)
	mux.HandleFunc("GET /api/datasets", a.listDatasets)
	mux.HandleFunc("GET /api/datasets/{id}", a.getDataset)
	mux.HandleFunc("DELETE /api/datasets/{id}", a.deleteDataset)
	mux.HandleFunc("POST /api/datasets/{id}/upload-urls", a.generateUploadURLs)
	mux.HandleFunc("POST /api/datasets/{id}/caption", a.triggerCaptioning)
	mux.HandleFunc("PUT /api/datasets/{id}/images/{image}/caption", a.updateCaption)

	// Training routes
	mux.HandleFunc("GET /api/training/presets", a.listPresets)
	mux.HandleFunc("POST /api/training/jobs", a.submitTrainingJob)
	mux.HandleFunc("GET /api/training/jobs", a.listTrainingJobs)
	mux.HandleFunc("GET /api/training/jobs/{id}", a.getTrainingJob)
	mux.HandleFunc("GET /api/training/jobs/{id}/metrics", a.getTrainingJobMetrics)
	mux.HandleFunc("GET /api/training/jobs/{id}/checkpoints", a.listCheckpoints)
	mux.HandleFunc("POST /api/training/jobs/{id}/cancel", a.cancelTrainingJob)

	// LoRA routes
	mux.HandleFunc("GET /api/loras", a.listLoRAs)
	mux.HandleFunc("GET /api/loras/{id}", a.getLoRA)
	mux.HandleFunc("POST /api/loras/upload", a.uploadLoRA)
	mux.HandleFunc("POST /api/loras/promote", a.promoteLora)

	// MLflow artifact proxy — dashboard can't reach MLflow directly
	mux.HandleFunc("GET /api/mlflow/artifacts", a.proxyMLflowArtifact)

	// Model routes (register specific paths before the general /api/models)
	mux.HandleFunc("GET /api/models/all", a.listAllModels)
	mux.HandleFunc("POST /api/models/downloads", a.submitDownload)
	mux.HandleFunc("GET /api/models/downloads", a.listDownloads)
	mux.HandleFunc("GET /api/models/downloads/{id}", a.getDownload)
	mux.HandleFunc("POST /api/models/downloads/{id}/cancel", a.cancelDownload)
	mux.HandleFunc("GET /api/models", a.listModels)
}

// --- Workspace handlers ---

func (a *API) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	workspaces, err := a.workspaceService.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []WorkspaceResponse
	for _, ws := range workspaces {
		resp = append(resp, WorkspaceResponse{
			Name:        ws.Name,
			Created:     ws.Created,
			HasInstance: ws.HasInstance,
		})
	}
	if resp == nil {
		resp = []WorkspaceResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req CreateWorkspaceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if !validName(w, "workspace", req.Name) {
		return
	}

	if err := a.workspaceService.Create(r.Context(), req.Name); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]string{"name": req.Name})
}

func (a *API) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validName(w, "workspace", name) {
		return
	}
	if err := a.workspaceService.Delete(r.Context(), name); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Instance handlers ---

func (a *API) listInstances(w http.ResponseWriter, r *http.Request) {
	instances, err := a.instanceService.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []InstanceResponse
	for _, inst := range instances {
		resp = append(resp, InstanceResponse{
			Workspace: inst.Workspace,
			Status:    inst.Status,
			URL:       inst.URL,
		})
	}
	if resp == nil {
		resp = []InstanceResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) startInstance(w http.ResponseWriter, r *http.Request) {
	workspace := r.PathValue("workspace")
	if !validName(w, "workspace", workspace) {
		return
	}
	if err := a.instanceService.Start(r.Context(), workspace); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "starting"})
}

func (a *API) stopInstance(w http.ResponseWriter, r *http.Request) {
	workspace := r.PathValue("workspace")
	if !validName(w, "workspace", workspace) {
		return
	}
	if err := a.instanceService.Stop(r.Context(), workspace); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

func (a *API) deleteInstance(w http.ResponseWriter, r *http.Request) {
	workspace := r.PathValue("workspace")
	if !validName(w, "workspace", workspace) {
		return
	}
	if err := a.instanceService.Delete(r.Context(), workspace); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Endpoint handlers ---

func (a *API) listEndpoints(w http.ResponseWriter, r *http.Request) {
	endpoints, err := k8s.ListEndpoints(r.Context(), a.dispatcherURL, a.externalAPIURL)
	if err != nil {
		// Return empty list instead of error — dispatcher may not be running
		writeJSON(w, http.StatusOK, []EndpointResponse{})
		return
	}

	resp := make([]EndpointResponse, len(endpoints))
	for i, ep := range endpoints {
		resp[i] = EndpointResponse{Name: ep.Name, URL: ep.URL}
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Dispatcher proxy handlers ---

func (a *API) dispatcherPools(w http.ResponseWriter, r *http.Request) {
	pools, err := k8s.ListPools(r.Context(), a.dispatcherURL)
	if err != nil {
		writeJSON(w, http.StatusOK, []PoolStatusResponse{})
		return
	}

	resp := make([]PoolStatusResponse, len(pools))
	for i, pool := range pools {
		ready, _, err := a.k8sClient.GetPoolDeploymentStatus(r.Context(), pool.Name)
		status := "offline"
		if err == nil {
			if ready > 0 {
				status = "ready"
			} else if pool.MinReplicas > 0 {
				status = "scaling"
			}
		}

		resp[i] = PoolStatusResponse{
			Name:          pool.Name,
			Workflows:     pool.Workflows,
			MinReplicas:   pool.MinReplicas,
			MaxReplicas:   pool.MaxReplicas,
			ReadyReplicas: ready,
			Status:        status,
			GPUTier:       pool.GPUTier,
			VRAMEstMB:     pool.VRAMEstMB,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) dispatcherWorkflowMeta(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validName(w, "workflow", name) {
		return
	}
	meta, err := k8s.GetWorkflowMeta(r.Context(), a.dispatcherURL, name)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(meta)
}

func (a *API) dispatcherGenerate(w http.ResponseWriter, r *http.Request) {
	data, status, err := k8s.ProxyDispatcher(r.Context(), a.dispatcherURL, "POST", "/v1/images/generations", r.Body, "application/json")
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	// Rewrite output URLs to go through our proxy.
	rewritten := rewriteDispatcherOutputURLs(data)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(rewritten)
}

func (a *API) dispatcherEdit(w http.ResponseWriter, r *http.Request) {
	data, status, err := k8s.ProxyDispatcher(r.Context(), a.dispatcherURL, "POST", "/v1/images/edits", r.Body, r.Header.Get("Content-Type"))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	rewritten := rewriteDispatcherOutputURLs(data)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(rewritten)
}

func (a *API) dispatcherOutput(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	filename := r.PathValue("filename")
	if !validName(w, "workflow", name) {
		return
	}
	data, contentType, err := k8s.FetchOutput(r.Context(), a.dispatcherURL, name, filename)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Write(data)
}

// uploadInputImage writes an uploaded image to /models/input/ on the shared EFS volume.
// Production pool pods symlink /app/input → /models/input, so the image becomes
// available to all pools' ComfyUI LoadImage nodes.
func (a *API) uploadInputImage(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing image field: "+err.Error())
		return
	}
	defer file.Close()

	// Sanitize filename — strip directory components
	filename := filepath.Base(header.Filename)
	if filename == "." || filename == "/" {
		writeError(w, http.StatusBadRequest, "invalid filename")
		return
	}

	inputDir := filepath.Join(a.modelService.ModelsRoot(), "input")
	if err := os.MkdirAll(inputDir, 0755); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create input directory: "+err.Error())
		return
	}

	dst, err := os.Create(filepath.Join(inputDir, filename))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create file: "+err.Error())
		return
	}
	defer dst.Close()

	if _, err := io.Copy(dst, file); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to write file: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"filename": filename})
}

// listInputImages returns the list of images in /models/input/.
func (a *API) listInputImages(w http.ResponseWriter, r *http.Request) {
	inputDir := filepath.Join(a.modelService.ModelsRoot(), "input")
	entries, err := os.ReadDir(inputDir)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, []string{})
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to read input directory: "+err.Error())
		return
	}

	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if names == nil {
		names = []string{}
	}
	writeJSON(w, http.StatusOK, names)
}

// uploadLoRA writes an uploaded LoRA file to /models/loras/ on the shared EFS volume.
// Production pool pods symlink /app/models/loras → /models/loras, so the file becomes
// available to all pools' ComfyUI LoraLoader nodes.
func (a *API) uploadLoRA(w http.ResponseWriter, r *http.Request) {
	// LoRA files can be large (hundreds of MB), allow up to 512MB.
	if err := r.ParseMultipartForm(512 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing file field: "+err.Error())
		return
	}
	defer file.Close()

	// Sanitize filename — strip directory components
	filename := filepath.Base(header.Filename)
	if filename == "." || filename == "/" {
		writeError(w, http.StatusBadRequest, "invalid filename")
		return
	}

	// Only allow model file extensions
	lower := strings.ToLower(filename)
	if !strings.HasSuffix(lower, ".safetensors") && !strings.HasSuffix(lower, ".ckpt") &&
		!strings.HasSuffix(lower, ".pt") && !strings.HasSuffix(lower, ".pth") && !strings.HasSuffix(lower, ".bin") {
		writeError(w, http.StatusBadRequest, "invalid file type: only .safetensors, .ckpt, .pt, .pth, .bin are allowed")
		return
	}

	loraDir := filepath.Join(a.modelService.ModelsRoot(), "loras")
	if err := os.MkdirAll(loraDir, 0755); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create loras directory: "+err.Error())
		return
	}

	dst, err := os.Create(filepath.Join(loraDir, filename))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create file: "+err.Error())
		return
	}
	defer dst.Close()

	written, err := io.Copy(dst, file)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to write file: "+err.Error())
		return
	}

	sizeMB := float64(written) / (1024 * 1024)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"filename": filename,
		"size_mb":  float64(int(sizeMB*100)) / 100,
	})
}

// --- GPU handlers ---

func (a *API) gpuNodeSummary(w http.ResponseWriter, r *http.Request) {
	summary, err := a.instanceService.GPUSummary(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, GPUNodeSummaryResponse{
		Total: summary.Total,
		Ready: summary.Ready,
	})
}

// --- Dataset handlers ---

func (a *API) createDataset(w http.ResponseWriter, r *http.Request) {
	var req CreateDatasetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if req.Type == "" {
		writeError(w, http.StatusBadRequest, "type is required")
		return
	}

	dataset, err := a.datasetService.Create(r.Context(), req.Name, req.Type, req.TriggerWord)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, DatasetResponse{
		ID:          dataset.ID,
		Name:        dataset.Name,
		Type:        dataset.Type,
		TriggerWord: dataset.TriggerWord,
		Status:      dataset.Status,
		ImageCount:  dataset.ImageCount,
		CreatedAt:   dataset.CreatedAt,
	})
}

func (a *API) listDatasets(w http.ResponseWriter, r *http.Request) {
	datasets, err := a.datasetService.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []DatasetSummaryResponse
	for _, ds := range datasets {
		resp = append(resp, DatasetSummaryResponse{
			ID:          ds.ID,
			Name:        ds.Name,
			Type:        ds.Type,
			TriggerWord: ds.TriggerWord,
			Status:      ds.Status,
			ImageCount:  ds.ImageCount,
			CreatedAt:   ds.CreatedAt,
		})
	}
	if resp == nil {
		resp = []DatasetSummaryResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) getDataset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	dataset, err := a.datasetService.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var images []DatasetImageResponse
	for _, img := range dataset.Images {
		images = append(images, DatasetImageResponse{
			Name:    img.Name,
			URL:     img.URL,
			Caption: img.Caption,
		})
	}

	writeJSON(w, http.StatusOK, DatasetResponse{
		ID:          dataset.ID,
		Name:        dataset.Name,
		Type:        dataset.Type,
		TriggerWord: dataset.TriggerWord,
		Status:      dataset.Status,
		ImageCount:  dataset.ImageCount,
		CreatedAt:   dataset.CreatedAt,
		Images:      images,
	})
}

func (a *API) deleteDataset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.datasetService.Delete(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) generateUploadURLs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var req GenerateUploadURLsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if len(req.Filenames) == 0 {
		writeError(w, http.StatusBadRequest, "filenames is required and must not be empty")
		return
	}

	urls, err := a.datasetService.GenerateUploadURLs(r.Context(), id, req.Filenames)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var resp []PresignedURLResponse
	for _, u := range urls {
		resp = append(resp, PresignedURLResponse{
			Filename: u.Filename,
			URL:      u.URL,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) triggerCaptioning(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	datasetID, err := a.datasetService.TriggerCaptioning(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]string{"dataset_id": datasetID, "status": "captioning"})
}

func (a *API) updateCaption(w http.ResponseWriter, r *http.Request) {
	datasetID := r.PathValue("id")
	imageName := r.PathValue("image")

	var req UpdateCaptionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := a.datasetService.UpdateCaption(r.Context(), datasetID, imageName, req.Caption); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

// --- Training handlers ---

func (a *API) listPresets(w http.ResponseWriter, r *http.Request) {
	presets := a.trainingService.ListPresets()
	writeJSON(w, http.StatusOK, presets)
}

func (a *API) submitTrainingJob(w http.ResponseWriter, r *http.Request) {
	var req SubmitTrainingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	svcReq := service.SubmitTrainingRequest{
		DatasetID:   req.DatasetID,
		BaseModel:   req.BaseModel,
		Preset:      req.Preset,
		LoRAName:    req.LoRAName,
		TriggerWord: req.TriggerWord,
		SkipCaption: req.SkipCaption,
		NumGPUs:     req.NumGPUs,
	}
	if req.CustomParams != nil {
		svcReq.CustomParams = &service.TrainingParams{
			Steps:              req.CustomParams.Steps,
			LearningRate:       req.CustomParams.LearningRate,
			LoRArank:           req.CustomParams.LoRArank,
			Resolution:         req.CustomParams.Resolution,
			SampleInterval:     req.CustomParams.SampleInterval,
			SamplePrompts:      req.CustomParams.SamplePrompts,
			CheckpointingSteps: req.CustomParams.CheckpointingSteps,
		}
	}

	job, err := a.trainingService.Submit(r.Context(), svcReq)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, TrainingJobResponse{
		WorkflowName: job.WorkflowName,
		DatasetID:    job.DatasetID,
		LoRAName:     job.LoRAName,
		BaseModel:    job.BaseModel,
		Preset:       job.Preset,
		NumGPUs:      job.NumGPUs,
		Status:       job.Status,
	})
}

func (a *API) listTrainingJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := a.trainingService.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []TrainingJobSummaryResponse
	for _, job := range jobs {
		resp = append(resp, TrainingJobSummaryResponse{
			WorkflowName: job.WorkflowName,
			DatasetID:    job.DatasetID,
			LoRAName:     job.LoRAName,
			BaseModel:    job.BaseModel,
			Status:       job.Status,
			StartedAt:    job.StartedAt,
			FinishedAt:   job.FinishedAt,
			MLflowRunID:  job.MLflowRunID,
			MLflowRunURL: job.MLflowRunURL,
		})
	}
	if resp == nil {
		resp = []TrainingJobSummaryResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) getTrainingJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	job, err := a.trainingService.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var steps []TrainingStepResponse
	for _, s := range job.Steps {
		steps = append(steps, TrainingStepResponse{
			Name:  s.Name,
			Phase: s.Phase,
		})
	}

	writeJSON(w, http.StatusOK, TrainingJobResponse{
		WorkflowName: job.WorkflowName,
		DatasetID:    job.DatasetID,
		LoRAName:     job.LoRAName,
		BaseModel:    job.BaseModel,
		Preset:       job.Preset,
		NumGPUs:      job.NumGPUs,
		Status:       job.Status,
		StartedAt:    job.StartedAt,
		FinishedAt:   job.FinishedAt,
		Message:      job.Message,
		Steps:        steps,
		MLflowRunID:  job.MLflowRunID,
		MLflowRunURL: job.MLflowRunURL,
	})
}

func (a *API) getTrainingJobMetrics(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	metrics, err := a.trainingService.GetMetrics(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, metrics)
}

func (a *API) listCheckpoints(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	checkpoints, err := a.trainingService.ListCheckpoints(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, checkpoints)
}

func (a *API) cancelTrainingJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.trainingService.Cancel(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelling"})
}

// --- LoRA handlers ---

func (a *API) listLoRAs(w http.ResponseWriter, r *http.Request) {
	loras, err := a.loraService.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []LoRASummaryResponse
	for _, l := range loras {
		resp = append(resp, LoRASummaryResponse{
			ID:          l.ID,
			Name:        l.Name,
			TriggerWord: l.TriggerWord,
			BaseModel:   l.BaseModel,
			Status:      l.Status,
			Stage:       l.Stage,
			Version:     l.Version,
			CreatedAt:   l.CreatedAt,
		})
	}
	if resp == nil {
		resp = []LoRASummaryResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) promoteLora(w http.ResponseWriter, r *http.Request) {
	var req struct {
		S3Key    string `json:"s3_key"`
		LoRAName string `json:"lora_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.S3Key == "" || req.LoRAName == "" {
		writeError(w, http.StatusBadRequest, "s3_key and lora_name are required")
		return
	}

	efsRoot := a.modelService.ModelsRoot()
	efsPath, err := a.loraService.Promote(r.Context(), req.S3Key, req.LoRAName, efsRoot)
	if errors.Is(err, service.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status":   "promoted",
		"efs_path": efsPath,
	})
}

func (a *API) proxyMLflowArtifact(w http.ResponseWriter, r *http.Request) {
	if a.mlflowTrackingURI == "" {
		writeError(w, http.StatusServiceUnavailable, "MLflow not configured")
		return
	}

	runID := r.URL.Query().Get("run_id")
	path := r.URL.Query().Get("path")
	if runID == "" || path == "" {
		writeError(w, http.StatusBadRequest, "run_id and path are required")
		return
	}

	// Proxy the request to MLflow's get-artifact endpoint
	mlflowURL := fmt.Sprintf("%s/get-artifact?run_id=%s&path=%s",
		a.mlflowTrackingURI, url.QueryEscape(runID), url.QueryEscape(path))

	resp, err := http.Get(mlflowURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("failed to fetch artifact: %v", err))
		return
	}
	defer resp.Body.Close()

	// Forward content type and status
	for k, v := range resp.Header {
		for _, vv := range v {
			w.Header().Set(k, vv)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (a *API) getLoRA(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	lora, err := a.loraService.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, LoRAResponse{
		ID:             lora.ID,
		Name:           lora.Name,
		TriggerWord:    lora.TriggerWord,
		BaseModel:      lora.BaseModel,
		TrainingType:   lora.TrainingType,
		DatasetID:      lora.DatasetID,
		ArgoWorkflow:   lora.ArgoWorkflow,
		MlflowRunID:    lora.MlflowRunID,
		MlflowRunURL:   lora.MlflowRunURL,
		FilePath:       lora.FilePath,
		FileSizeMB:     lora.FileSizeMB,
		LoRAHash:       lora.LoRAHash,
		CreatedAt:      lora.CreatedAt,
		Status:         lora.Status,
		Version:        lora.Version,
		Stage:          lora.Stage,
		SampleImages:   lora.SampleImages,
		TrainingParams: lora.TrainingParams,
		Metrics:        lora.Metrics,
	})
}

// --- Model handlers ---

func (a *API) listModels(w http.ResponseWriter, r *http.Request) {
	models, err := a.modelService.ListBaseModels(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []BaseModelResponse
	for _, m := range models {
		resp = append(resp, BaseModelResponse{
			Name:     m.Name,
			Filename: m.Filename,
			Path:     m.Path,
		})
	}
	if resp == nil {
		resp = []BaseModelResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Model download handlers ---

func (a *API) listAllModels(w http.ResponseWriter, r *http.Request) {
	folders, err := a.modelService.ListAllModels(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []ModelFolderResponse
	for _, f := range folders {
		var files []ModelFileResponse
		for _, mf := range f.Files {
			files = append(files, ModelFileResponse{
				Name:   mf.Name,
				Path:   mf.Path,
				SizeMB: mf.SizeMB,
			})
		}
		resp = append(resp, ModelFolderResponse{
			Folder: f.Folder,
			Files:  files,
		})
	}
	if resp == nil {
		resp = []ModelFolderResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) submitDownload(w http.ResponseWriter, r *http.Request) {
	var req DownloadModelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Source == "" {
		writeError(w, http.StatusBadRequest, "source is required")
		return
	}
	if req.DestFolder == "" {
		writeError(w, http.StatusBadRequest, "dest_folder is required")
		return
	}

	job, err := a.modelService.SubmitDownload(r.Context(), req.Source, req.DestFolder, req.Filename)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, DownloadJobResponse{
		WorkflowName: job.WorkflowName,
		Source:       job.Source,
		DestFolder:   job.DestFolder,
		Status:       job.Status,
	})
}

func (a *API) listDownloads(w http.ResponseWriter, r *http.Request) {
	jobs, err := a.modelService.ListDownloads(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var resp []DownloadJobResponse
	for _, job := range jobs {
		resp = append(resp, DownloadJobResponse{
			WorkflowName: job.WorkflowName,
			Source:       job.Source,
			DestFolder:   job.DestFolder,
			Status:       job.Status,
			StartedAt:    job.StartedAt,
		})
	}
	if resp == nil {
		resp = []DownloadJobResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) getDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	job, err := a.modelService.GetDownloadStatus(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, DownloadJobResponse{
		WorkflowName: job.WorkflowName,
		Source:       job.Source,
		DestFolder:   job.DestFolder,
		Status:       job.Status,
		StartedAt:    job.StartedAt,
		FinishedAt:   job.FinishedAt,
		Message:      job.Message,
	})
}

func (a *API) cancelDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.modelService.CancelDownload(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelling"})
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, ErrorResponse{Error: msg})
}
