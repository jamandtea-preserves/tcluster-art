// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobs"
)

// generateImage handles POST /v1/images/generations.
func (d *dispatcher) generateImage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req ImageGenerationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid request body: " + err.Error()})
		return
	}

	if req.N <= 0 {
		req.N = 1
	}
	if req.ResponseFormat == "" {
		req.ResponseFormat = "url"
	}
	if req.ResponseFormat != "url" && req.ResponseFormat != "b64_json" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "response_format must be \"url\" or \"b64_json\""})
		return
	}
	if req.Model == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "model is required"})
		return
	}
	if req.Prompt == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "prompt is required"})
		return
	}

	metadata := d.deps.Metadata()
	meta, ok := metadata[req.Model]
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "model not found: " + req.Model})
		return
	}
	if meta.Type != "generation" && meta.Type != "both" {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "model does not support generation: " + req.Model})
		return
	}

	if _, ok := d.deps.Workflows()[req.Model]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "workflow not found: " + req.Model})
		return
	}

	if d.deps.PoolConfig().Policy == "none" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pools configured"})
		return
	}
	if msg := d.requirePeakVRAM(req.Model); msg != "" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: msg})
		return
	}

	ctx, span := otel.Tracer("dispatcher").Start(ctx, "generateImage")
	defer span.End()
	span.SetAttributes(
		attribute.String("comfyui.model", req.Model),
		attribute.Int("comfyui.n", req.N),
	)

	// If jobs API is enabled, route through job system.
	if d.deps.EnableJobsAPI {
		d.generateImageViaJobs(ctx, w, req, meta, span)
		return
	}

	// Legacy direct-to-pod path.
	d.generateImageLegacy(ctx, w, req, meta, span)
}

// editImage handles POST /v1/images/edits.
func (d *dispatcher) editImage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid multipart form: " + err.Error()})
		return
	}

	model := r.FormValue("model")
	prompt := r.FormValue("prompt")
	size := r.FormValue("size")
	nStr := r.FormValue("n")
	responseFormat := r.FormValue("response_format")

	if model == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "model is required"})
		return
	}
	if prompt == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "prompt is required"})
		return
	}

	n := 1
	if nStr != "" {
		var err error
		n, err = strconv.Atoi(nStr)
		if err != nil || n <= 0 {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "n must be a positive integer"})
			return
		}
	}

	if responseFormat == "" {
		responseFormat = "url"
	}
	if responseFormat != "url" && responseFormat != "b64_json" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "response_format must be \"url\" or \"b64_json\""})
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "image file is required: " + err.Error()})
		return
	}
	defer file.Close()

	metadata := d.deps.Metadata()
	meta, ok := metadata[model]
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "model not found: " + model})
		return
	}
	if meta.Type != "edit" && meta.Type != "both" {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "model does not support editing: " + model})
		return
	}
	if meta.Image == nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "model metadata missing image field mapping"})
		return
	}

	if _, ok := d.deps.Workflows()[model]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "workflow not found: " + model})
		return
	}
	if msg := d.requirePeakVRAM(model); msg != "" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: msg})
		return
	}
	if d.deps.PoolConfig().Policy == "none" {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pools configured"})
		return
	}

	ctx, span := otel.Tracer("dispatcher").Start(ctx, "editImage")
	defer span.End()
	span.SetAttributes(
		attribute.String("comfyui.model", model),
		attribute.Int("comfyui.n", n),
	)

	// Read the uploaded image into memory.
	imageBytes, err := io.ReadAll(file)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "failed to read image: " + err.Error()})
		return
	}

	// If jobs API is enabled, route through job system.
	if d.deps.EnableJobsAPI {
		d.editImageViaJobs(ctx, w, model, prompt, size, n, responseFormat, header.Filename, imageBytes, meta, span)
		return
	}

	// Legacy direct-to-pod path.
	d.editImageLegacy(ctx, w, model, prompt, size, n, responseFormat, header.Filename, imageBytes, meta, span)
}

// listModels handles GET /v1/models.
// It returns all workflows that have metadata as OpenAI-compatible model entries.
//
// INTEGRATION: This method references d.deps.Metadata() which must be added
// to the Deps struct. The orchestrator will add the field and remove the build
// tag during integration.
func (d *dispatcher) listModels(w http.ResponseWriter, r *http.Request) {
	metadata := d.deps.Metadata()

	models := make([]OpenAIModel, 0, len(metadata))
	for name := range metadata {
		models = append(models, OpenAIModel{
			ID:      name,
			Object:  "model",
			OwnedBy: "comfyui",
		})
	}

	// Sort for deterministic output.
	sort.Slice(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})

	writeJSON(w, http.StatusOK, OpenAIModelList{
		Object: "list",
		Data:   models,
	})
}

// ---------------------------------------------------------------------------
// Job-backed adapters
// ---------------------------------------------------------------------------

// generateImageViaJobs creates a job per iteration and formats the OpenAI response.
func (d *dispatcher) generateImageViaJobs(ctx context.Context, w http.ResponseWriter, req ImageGenerationRequest, meta *config.WorkflowMetadata, span interface{ SetAttributes(...attribute.KeyValue) }) {
	overrides := buildOverridesFromMeta(meta, req)
	ensureRandomSeed(meta, overrides)

	data := make([]ImageData, 0, req.N)
	for i := 0; i < req.N; i++ {
		iterOverrides := copyOverrides(overrides)
		if i > 0 {
			if seedRef, hasSeed := meta.Extra["seed"]; hasSeed {
				if nodeFields, ok := iterOverrides[seedRef.Node]; ok {
					if seedVal, ok := nodeFields[seedRef.Field]; ok {
						iterOverrides[seedRef.Node][seedRef.Field] = incrementSeed(seedVal, i)
					}
				}
			}
		}

		inputsJSON, _ := json.Marshal(iterOverrides)
		job, err := d.submitAndWaitJob(ctx, jobRequest{
			workflow: req.Model,
			inputs:   inputsJSON,
			wait:     true,
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "generation failed: " + err.Error()})
			return
		}
		if job.Status != jobs.StatusCompleted {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "generation failed with status: " + string(job.Status)})
			return
		}

		filenames := d.outputFilenamesFromJob(job)
		if len(filenames) == 0 {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "no output images produced"})
			return
		}

		for _, filename := range filenames {
			imgData := ImageData{RevisedPrompt: req.Prompt}
			switch req.ResponseFormat {
			case "b64_json":
				b64, err := d.fetchOutputAsBase64(ctx, job, filename)
				if err != nil {
					writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to fetch output: " + err.Error()})
					return
				}
				imgData.B64JSON = b64
			case "url":
				imgData.URL = "/workflows/" + req.Model + "/output/" + filename
			}
			data = append(data, imgData)
		}
	}

	writeJSON(w, http.StatusOK, ImageResponse{
		Created: time.Now().Unix(),
		Data:    data,
	})
}

// editImageViaJobs creates a job with the uploaded image and formats the OpenAI response.
func (d *dispatcher) editImageViaJobs(ctx context.Context, w http.ResponseWriter, model, prompt, size string, n int, responseFormat, imageFilename string, imageBytes []byte, meta *config.WorkflowMetadata, span interface{ SetAttributes(...attribute.KeyValue) }) {
	genReq := ImageGenerationRequest{
		Model:  model,
		Prompt: prompt,
		Size:   size,
	}
	overrides := buildOverridesFromMeta(meta, genReq)
	ensureRandomSeed(meta, overrides)

	// Replace the image field with a $file placeholder.
	imageNode := meta.Image.Node
	imageField := meta.Image.Field
	if overrides[imageNode] == nil {
		overrides[imageNode] = make(map[string]any)
	}
	overrides[imageNode][imageField] = map[string]any{"$file": imageFilename}

	files := map[string][]byte{imageFilename: imageBytes}

	data := make([]ImageData, 0, n)
	for i := 0; i < n; i++ {
		iterOverrides := copyOverrides(overrides)
		if i > 0 {
			if seedRef, hasSeed := meta.Extra["seed"]; hasSeed {
				if nodeFields, ok := iterOverrides[seedRef.Node]; ok {
					if seedVal, ok := nodeFields[seedRef.Field]; ok {
						iterOverrides[seedRef.Node][seedRef.Field] = incrementSeed(seedVal, i)
					}
				}
			}
		}

		inputsJSON, _ := json.Marshal(iterOverrides)
		job, err := d.submitAndWaitJob(ctx, jobRequest{
			workflow: model,
			inputs:   inputsJSON,
			files:    files,
			wait:     true,
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "edit failed: " + err.Error()})
			return
		}
		if job.Status != jobs.StatusCompleted {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "edit failed with status: " + string(job.Status)})
			return
		}

		filenames := d.outputFilenamesFromJob(job)
		if len(filenames) == 0 {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "no output images produced"})
			return
		}

		for _, filename := range filenames {
			imgData := ImageData{RevisedPrompt: prompt}
			switch responseFormat {
			case "b64_json":
				b64, err := d.fetchOutputAsBase64(ctx, job, filename)
				if err != nil {
					writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to fetch output: " + err.Error()})
					return
				}
				imgData.B64JSON = b64
			case "url":
				imgData.URL = "/workflows/" + model + "/output/" + filename
			}
			data = append(data, imgData)
		}
	}

	writeJSON(w, http.StatusOK, ImageResponse{
		Created: time.Now().Unix(),
		Data:    data,
	})
}

// outputFilenamesFromJob extracts output image filenames from a completed job's history.
func (d *dispatcher) outputFilenamesFromJob(job *jobs.Job) []string {
	if len(job.RawComfyUIHistory) == 0 {
		return nil
	}
	outputs := extractOutputsFromHistory(job.ComfyUIPromptID, job.RawComfyUIHistory)
	return extractOutputImages(outputs)
}

// podURLFromPodIP builds an absolute ComfyUI pod URL from a job's recorded
// pod IP. It tolerates both the current bare-host form ("10.0.3.4") and
// legacy full-URL values that older worker builds stored in Redis
// ("http://10.0.3.4:8188"). Without this, a legacy record would be
// re-wrapped as "http://http://10.0.3.4:8188:8188", which the net/url parser
// collapses to a bogus host named "http".
func podURLFromPodIP(podIP string) string {
	if strings.Contains(podIP, "://") {
		return podIP
	}
	return fmt.Sprintf("http://%s:8188", podIP)
}

// fetchOutputAsBase64 reads an output file from the ComfyUI pod and returns it as base64.
// Uses the pod IP that actually ran the job — NOT ClientForWorkflow, which re-resolves
// DNS and may land on a different replica that doesn't have the output file.
func (d *dispatcher) fetchOutputAsBase64(ctx context.Context, job *jobs.Job, filename string) (string, error) {
	if job.PodIP == "" {
		return "", fmt.Errorf("job %s has no pod IP recorded", job.ID)
	}
	podURL := podURLFromPodIP(job.PodIP)
	client := comfyui.NewClientWithHTTP(podURL, d.deps.Router.HTTPClient())
	body, _, err := client.GetOutput(ctx, filename)
	if err != nil {
		return "", err
	}
	imgBytes, err := io.ReadAll(body)
	body.Close()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(imgBytes), nil
}

// ---------------------------------------------------------------------------
// Legacy direct-to-pod adapters (used when jobs API is disabled)
// ---------------------------------------------------------------------------

func (d *dispatcher) generateImageLegacy(ctx context.Context, w http.ResponseWriter, req ImageGenerationRequest, meta *config.WorkflowMetadata, span interface{ SetAttributes(...attribute.KeyValue) }) {
	workflows := d.deps.Workflows()
	baseWorkflow := workflows[req.Model]

	client, err := d.deps.Router.ClientForWorkflow(ctx, req.Model)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pool available for model: " + req.Model})
		return
	}

	overrides := buildOverridesFromMeta(meta, req)
	ensureRandomSeed(meta, overrides)

	data := make([]ImageData, 0, req.N)
	for i := 0; i < req.N; i++ {
		iterOverrides := copyOverrides(overrides)
		if i > 0 {
			if seedRef, hasSeed := meta.Extra["seed"]; hasSeed {
				if nodeFields, ok := iterOverrides[seedRef.Node]; ok {
					if seedVal, ok := nodeFields[seedRef.Field]; ok {
						iterOverrides[seedRef.Node][seedRef.Field] = incrementSeed(seedVal, i)
					}
				}
			}
		}

		merged, err := mergeInputs(baseWorkflow, iterOverrides)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to merge inputs: " + err.Error()})
			return
		}

		promptID, err := client.QueuePrompt(ctx, merged)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to queue prompt: " + err.Error()})
			return
		}

		outputs, status, _, err := pollForCompletionCounted(ctx, client, promptID)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "generation failed: " + err.Error()})
			return
		}
		if status == "error" {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "generation failed with error status"})
			return
		}

		filenames := extractOutputImages(outputs)
		for _, filename := range filenames {
			imgData := ImageData{RevisedPrompt: req.Prompt}
			switch req.ResponseFormat {
			case "b64_json":
				body, _, err := client.GetOutput(ctx, filename)
				if err != nil {
					writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to fetch output image: " + err.Error()})
					return
				}
				imgBytes, _ := io.ReadAll(body)
				body.Close()
				imgData.B64JSON = base64.StdEncoding.EncodeToString(imgBytes)
			case "url":
				imgData.URL = "/workflows/" + req.Model + "/output/" + filename
			}
			data = append(data, imgData)
		}
	}

	writeJSON(w, http.StatusOK, ImageResponse{Created: time.Now().Unix(), Data: data})
}

func (d *dispatcher) editImageLegacy(ctx context.Context, w http.ResponseWriter, model, prompt, size string, n int, responseFormat, imageFilename string, imageBytes []byte, meta *config.WorkflowMetadata, span interface{ SetAttributes(...attribute.KeyValue) }) {
	workflows := d.deps.Workflows()
	baseWorkflow := workflows[model]

	client, err := d.deps.Router.ClientForWorkflow(ctx, model)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no pool available for model: " + model})
		return
	}

	// Upload image to ComfyUI pod.
	uploadedName, err := client.UploadImage(ctx, imageFilename, bytes.NewReader(imageBytes))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to upload image: " + err.Error()})
		return
	}

	genReq := ImageGenerationRequest{Model: model, Prompt: prompt, Size: size}
	overrides := buildOverridesFromMeta(meta, genReq)
	ensureRandomSeed(meta, overrides)

	if overrides[meta.Image.Node] == nil {
		overrides[meta.Image.Node] = make(map[string]any)
	}
	overrides[meta.Image.Node][meta.Image.Field] = uploadedName

	data := make([]ImageData, 0, n)
	for i := 0; i < n; i++ {
		iterOverrides := copyOverrides(overrides)
		if i > 0 {
			if seedRef, hasSeed := meta.Extra["seed"]; hasSeed {
				if nodeFields, ok := iterOverrides[seedRef.Node]; ok {
					if seedVal, ok := nodeFields[seedRef.Field]; ok {
						iterOverrides[seedRef.Node][seedRef.Field] = incrementSeed(seedVal, i)
					}
				}
			}
		}

		merged, err := mergeInputs(baseWorkflow, iterOverrides)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to merge inputs: " + err.Error()})
			return
		}

		promptID, err := client.QueuePrompt(ctx, merged)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to queue prompt: " + err.Error()})
			return
		}

		outputs, status, _, err := pollForCompletionCounted(ctx, client, promptID)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "edit failed: " + err.Error()})
			return
		}
		if status == "error" {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "edit failed with error status"})
			return
		}

		filenames := extractOutputImages(outputs)
		for _, filename := range filenames {
			imgData := ImageData{RevisedPrompt: prompt}
			switch responseFormat {
			case "b64_json":
				body, _, err := client.GetOutput(ctx, filename)
				if err != nil {
					writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: "failed to fetch output image: " + err.Error()})
					return
				}
				imgBytes, _ := io.ReadAll(body)
				body.Close()
				imgData.B64JSON = base64.StdEncoding.EncodeToString(imgBytes)
			case "url":
				imgData.URL = "/workflows/" + model + "/output/" + filename
			}
			data = append(data, imgData)
		}
	}

	writeJSON(w, http.StatusOK, ImageResponse{Created: time.Now().Unix(), Data: data})
}
