// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

// OpenAI Images API request/response types.

// ImageGenerationRequest represents a request to the OpenAI-compatible
// image generation endpoint (POST /v1/images/generations).
type ImageGenerationRequest struct {
	Model          string         `json:"model"`
	Prompt         string         `json:"prompt"`
	N              int            `json:"n,omitempty"`
	Size           string         `json:"size,omitempty"`            // "1024x1024"
	Quality        string         `json:"quality,omitempty"`         // maps to quality_presets
	ResponseFormat string         `json:"response_format,omitempty"` // "url" or "b64_json"
	ExtraBody      map[string]any `json:"extra_body,omitempty"`      // maps to meta.Extra fields
}

// ImageResponse is the OpenAI-compatible response for image endpoints.
type ImageResponse struct {
	Created int64       `json:"created"`
	Data    []ImageData `json:"data"`
}

// ImageData represents a single generated image in the response.
type ImageData struct {
	URL           string `json:"url,omitempty"`
	B64JSON       string `json:"b64_json,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

// OpenAIModel represents a model entry in the OpenAI models list.
type OpenAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// OpenAIModelList is the response body for GET /v1/models.
type OpenAIModelList struct {
	Object string        `json:"object"`
	Data   []OpenAIModel `json:"data"`
}
