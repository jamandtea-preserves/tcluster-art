// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package comfyui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
)

// Client is an HTTP client for the ComfyUI API pool.
type Client struct {
	poolURL    string
	httpClient *http.Client
}

// NewClient creates a new ComfyUI API client.
func NewClient(poolURL string) *Client {
	return &Client{
		poolURL:    poolURL,
		httpClient: &http.Client{},
	}
}

// NewClientWithHTTP creates a new ComfyUI API client using the provided http.Client.
func NewClientWithHTTP(poolURL string, httpClient *http.Client) *Client {
	return &Client{
		poolURL:    poolURL,
		httpClient: httpClient,
	}
}

// PoolURL returns the base URL this client talks to.
func (c *Client) PoolURL() string { return c.poolURL }

// QueuePrompt sends a workflow to ComfyUI's /prompt endpoint and returns the
// prompt_id from the response.
func (c *Client) QueuePrompt(ctx context.Context, workflow json.RawMessage) (string, error) {
	body := map[string]json.RawMessage{
		"prompt": workflow,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("marshaling prompt request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.poolURL+"/prompt", bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("sending prompt request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("prompt request failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		PromptID string `json:"prompt_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding prompt response: %w", err)
	}

	return result.PromptID, nil
}

// GetHistory retrieves the execution history for a given prompt ID.
func (c *Client) GetHistory(ctx context.Context, promptID string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.poolURL+"/history/"+promptID, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching history: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("history request failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading history response: %w", err)
	}

	return json.RawMessage(data), nil
}

// GetQueue queries the ComfyUI /queue endpoint and returns the number of
// running and pending items.
func (c *Client) GetQueue(ctx context.Context) (running int, pending int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.poolURL+"/queue", nil)
	if err != nil {
		return 0, 0, fmt.Errorf("creating queue request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("fetching queue: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("queue request failed (status %d)", resp.StatusCode)
	}
	var result struct {
		QueueRunning []json.RawMessage `json:"queue_running"`
		QueuePending []json.RawMessage `json:"queue_pending"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, 0, fmt.Errorf("decoding queue response: %w", err)
	}
	return len(result.QueueRunning), len(result.QueuePending), nil
}

// GetOutput retrieves an output file from ComfyUI's /view endpoint.
// Returns the response body, content-type, and any error.
func (c *Client) GetOutput(ctx context.Context, filename string) (io.ReadCloser, string, error) {
	u := c.poolURL + "/view?filename=" + url.QueryEscape(filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", fmt.Errorf("creating request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetching output: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("output request failed (status %d)", resp.StatusCode)
	}

	return resp.Body, resp.Header.Get("Content-Type"), nil
}

// UploadImage uploads an image to ComfyUI's /upload/image endpoint.
// Returns the filename as stored by ComfyUI.
func (c *Client) UploadImage(ctx context.Context, filename string, data io.Reader) (string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("image", filename)
	if err != nil {
		return "", fmt.Errorf("creating form file: %w", err)
	}
	if _, err := io.Copy(part, data); err != nil {
		return "", fmt.Errorf("copying image data: %w", err)
	}
	writer.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.poolURL+"/upload/image", &buf)
	if err != nil {
		return "", fmt.Errorf("creating upload request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("uploading image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("upload failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding upload response: %w", err)
	}
	return result.Name, nil
}
