// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type EndpointInfo struct {
	Name string
	URL  string
}

// PoolStatus mirrors the dispatcher's pool status response.
type PoolStatus struct {
	Name        string   `json:"name"`
	Checkpoints []string `json:"checkpoints"`
	Workflows   []string `json:"workflows"`
	MinReplicas int32    `json:"min_replicas"`
	MaxReplicas int32    `json:"max_replicas"`
	GPUTier     string   `json:"gpu_tier"`
	VRAMEstMB   int      `json:"estimated_vram_mb"`
}

// PoolAdvisorResponse mirrors the dispatcher's pool advisor response.
type PoolAdvisorResponse struct {
	ActivePolicy string                  `json:"active_policy"`
	Workflows    []WorkflowSummary       `json:"workflows"`
	Policies     map[string]PolicyResult `json:"policies"`
}

type WorkflowSummary struct {
	Name       string `json:"name"`
	Checkpoint string `json:"checkpoint"`
	VRAMEstMB  int    `json:"estimated_vram_mb"`
}

type PolicyResult struct {
	Pools []PoolSpec `json:"pools"`
}

type PoolSpec struct {
	Name        string   `json:"name"`
	Checkpoints []string `json:"checkpoints"`
	Workflows   []string `json:"workflows"`
	VRAMEstMB   int      `json:"estimated_vram_mb"`
	GPUTier     string   `json:"gpu_tier"`
	MinReplicas int32    `json:"min_replicas"`
	MaxReplicas int32    `json:"max_replicas"`
}

// OpenAIModel mirrors the dispatcher's OpenAI model listing.
type OpenAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// PromptResponse mirrors the dispatcher's prompt response.
type PromptResponse struct {
	PromptID string          `json:"prompt_id"`
	Status   string          `json:"status,omitempty"`
	Outputs  json.RawMessage `json:"outputs,omitempty"`
}

// ListEndpoints fetches the workflow list from the dispatcher and returns
// them as endpoint entries with their external API URLs.
func ListEndpoints(ctx context.Context, dispatcherURL, externalBaseURL string) ([]EndpointInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", dispatcherURL+"/workflows", nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dispatcher returned %d", resp.StatusCode)
	}

	var workflows []struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&workflows); err != nil {
		return nil, err
	}

	endpoints := make([]EndpointInfo, len(workflows))
	for i, wf := range workflows {
		endpoints[i] = EndpointInfo{
			Name: wf.Name,
			URL:  externalBaseURL + "/workflows/" + wf.Name + "/prompt",
		}
	}
	return endpoints, nil
}

// ListPools fetches the pool status from the dispatcher.
func ListPools(ctx context.Context, dispatcherURL string) ([]PoolStatus, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", dispatcherURL+"/pools", nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dispatcher returned %d", resp.StatusCode)
	}

	var pools []PoolStatus
	if err := json.NewDecoder(resp.Body).Decode(&pools); err != nil {
		return nil, err
	}
	return pools, nil
}

// GetPoolAdvisor fetches the pool advisor response from the dispatcher.
func GetPoolAdvisor(ctx context.Context, dispatcherURL string) (*PoolAdvisorResponse, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", dispatcherURL+"/pool-advisor", nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dispatcher returned %d", resp.StatusCode)
	}

	var advisor PoolAdvisorResponse
	if err := json.NewDecoder(resp.Body).Decode(&advisor); err != nil {
		return nil, err
	}
	return &advisor, nil
}

// ListOpenAIModels fetches the OpenAI model listing from the dispatcher.
func ListOpenAIModels(ctx context.Context, dispatcherURL string) ([]OpenAIModel, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", dispatcherURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dispatcher returned %d", resp.StatusCode)
	}

	var result struct {
		Data []OpenAIModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result.Data, nil
}

// GenerateImage submits a prompt to the dispatcher and waits for completion.
func GenerateImage(ctx context.Context, dispatcherURL, workflow string, inputs map[string]map[string]any) (*PromptResponse, error) {
	body := map[string]any{"inputs": inputs}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}

	url := fmt.Sprintf("%s/workflows/%s/prompt?wait=true", dispatcherURL, workflow)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error string `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&errResp)
		if errResp.Error != "" {
			return nil, fmt.Errorf("dispatcher error: %s", errResp.Error)
		}
		return nil, fmt.Errorf("dispatcher returned %d", resp.StatusCode)
	}

	var result PromptResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

// FetchOutput fetches an output file from the dispatcher and returns the
// raw bytes and content type.
func FetchOutput(ctx context.Context, dispatcherURL, workflow, filename string) ([]byte, string, error) {
	u := fmt.Sprintf("%s/workflows/%s/output/%s", dispatcherURL, workflow, url.PathEscape(filename))
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, "", err
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetching output: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("output fetch returned %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("reading output: %w", err)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "image/png"
	}
	return data, contentType, nil
}

// EnsureSharedModelsPVC creates the shared models PVC if it doesn't already exist.
// This is called on startup so the PVC is available before any pods try to mount it.
// storageClass must name a ReadWriteMany-capable class; empty means the
// cluster default. size defaults to 200Gi when empty.
func (c *Client) EnsureSharedModelsPVC(ctx context.Context, storageClass, size string) error {
	if size == "" {
		size = "200Gi"
	}
	var storageClassName *string
	if storageClass != "" {
		storageClassName = strPtr(storageClass)
	}
	pvcName := "comfyui-models"
	_, err := c.clientset.CoreV1().PersistentVolumeClaims(Namespace).Get(ctx, pvcName, metav1.GetOptions{})
	if err == nil {
		return nil // already exists
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":    "comfyui",
				"app.kubernetes.io/part-of": "comfyui",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			StorageClassName: storageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(size),
				},
			},
		},
	}

	_, err = c.clientset.CoreV1().PersistentVolumeClaims(Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	return err
}

func strPtr(s string) *string { return &s }

// GetPoolDeploymentStatus returns ready and desired replicas for a pool deployment.
func (c *Client) GetPoolDeploymentStatus(ctx context.Context, poolName string) (int32, int32, error) {
	// Must match dispatcher k8s.ResourcePrefix + pool name convention.
	deployName := "cfy-" + poolName
	deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
	if err != nil {
		return 0, 0, err
	}
	desired := int32(1)
	if deploy.Spec.Replicas != nil {
		desired = *deploy.Spec.Replicas
	}
	return deploy.Status.ReadyReplicas, desired, nil
}

// GetWorkflowMeta fetches workflow metadata from the dispatcher.
func GetWorkflowMeta(ctx context.Context, dispatcherURL, name string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", dispatcherURL+"/workflows/"+url.PathEscape(name)+"/meta", nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dispatcher returned %d: %s", resp.StatusCode, string(body))
	}
	return json.RawMessage(body), nil
}

// ProxyDispatcher forwards a request to the dispatcher and returns the raw response.
func ProxyDispatcher(ctx context.Context, dispatcherURL, method, path string, body io.Reader, contentType string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, dispatcherURL+path, body)
	if err != nil {
		return nil, 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("dispatcher unreachable: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}
