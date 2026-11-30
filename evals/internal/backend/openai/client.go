// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package openai is the "openai-images" provider: any server that
// speaks the OpenAI Images API (POST /v1/images/generations, and
// /v1/images/edits for entries with an input image). That covers
// OpenAI itself, the platform dispatcher's OpenAI-compatible endpoints,
// and other compatible servers.
package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Request is one image request, independent of transport.
type Request struct {
	Model          string
	Prompt         string
	Size           string // "" to omit
	Quality        string // "" to omit
	ResponseFormat string // "" to omit
	// Seed is sent under SeedParam when both are set. The OpenAI API has
	// no seed; some compatible servers accept one. Params are field
	// names or dotted paths into nested objects ("extra_body.seed").
	Seed      *int64
	SeedParam string
	// NegativePrompt is sent under NegativePromptParam when both are set.
	NegativePrompt      string
	NegativePromptParam string
	// Extra fields merged into the request body (JSON) or sent as extra
	// form fields (multipart edits).
	Extra map[string]any
	// Image, when set, turns the request into an edit.
	Image *Image
}

// Image is an input image for an edit request.
type Image struct {
	Bytes       []byte
	Filename    string
	ContentType string
}

// Result is one generated image.
type Result struct {
	Bytes         []byte
	RevisedPrompt string
	RequestID     string
	Endpoint      string // "generations" or "edits"
}

// ImagesAPI is the seam between the provider and a server. Client is
// the HTTP implementation; Fake serves tests and dry runs.
type ImagesAPI interface {
	Generate(ctx context.Context, req Request) (*Result, error)
}

// Client talks to an OpenAI-compatible images API over HTTP.
type Client struct {
	baseURL string // normalized to end in /v1
	apiKey  string
	http    *http.Client
}

// NewClient returns a Client. baseURL may be given with or without the
// trailing /v1 ("https://api.openai.com/v1" and "http://localhost:8080"
// both work). apiKey is optional; when set it is sent as a bearer
// token.
func NewClient(baseURL, apiKey string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	base := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return &Client{baseURL: base, apiKey: apiKey, http: &http.Client{Timeout: timeout}}
}

type imagesResponse struct {
	Data []struct {
		B64JSON       string `json:"b64_json"`
		URL           string `json:"url"`
		RevisedPrompt string `json:"revised_prompt"`
	} `json:"data"`
}

// Generate sends one request and returns the first image.
func (c *Client) Generate(ctx context.Context, req Request) (*Result, error) {
	var (
		httpReq  *http.Request
		err      error
		endpoint = "generations"
	)
	if req.Image != nil {
		endpoint = "edits"
		httpReq, err = c.editRequest(ctx, req)
	} else {
		httpReq, err = c.generationRequest(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	c.auth(httpReq)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("POST /images/%s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read /images/%s response: %w", endpoint, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("POST /images/%s: %d %s", endpoint, resp.StatusCode, errorMessage(body))
	}

	var parsed imagesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode /images/%s response: %w", endpoint, err)
	}
	if len(parsed.Data) == 0 {
		return nil, fmt.Errorf("/images/%s returned no images", endpoint)
	}
	d := parsed.Data[0]
	out := &Result{RevisedPrompt: d.RevisedPrompt, RequestID: resp.Header.Get("X-Request-Id"), Endpoint: endpoint}
	switch {
	case d.B64JSON != "":
		out.Bytes, err = base64.StdEncoding.DecodeString(d.B64JSON)
		if err != nil {
			return nil, fmt.Errorf("decode b64_json: %w", err)
		}
	case d.URL != "":
		out.Bytes, err = c.fetch(ctx, d.URL)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("/images/%s returned neither b64_json nor url", endpoint)
	}
	return out, nil
}

// Body returns the request's top-level fields: Extra merged first, then
// the standard fields, then seed and negative prompt at their paths.
// Nested maps from Extra are copied before being written to, so the
// caller's params are never mutated.
func (req Request) Body() map[string]any {
	body := map[string]any{}
	for k, v := range req.Extra {
		body[k] = v
	}
	body["model"] = req.Model
	body["prompt"] = req.Prompt
	body["n"] = 1
	setIf(body, "size", req.Size)
	setIf(body, "quality", req.Quality)
	setIf(body, "response_format", req.ResponseFormat)
	if req.Seed != nil && req.SeedParam != "" {
		setPath(body, req.SeedParam, *req.Seed)
	}
	if req.NegativePrompt != "" && req.NegativePromptParam != "" {
		setPath(body, req.NegativePromptParam, req.NegativePrompt)
	}
	return body
}

// setPath sets a dotted path ("a.b.c") in m, creating or copying the
// intermediate maps.
func setPath(m map[string]any, path string, v any) {
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		next := map[string]any{}
		if existing, ok := m[k].(map[string]any); ok {
			for ek, ev := range existing {
				next[ek] = ev
			}
		}
		m[k] = next
		m = next
	}
	m[keys[len(keys)-1]] = v
}

func (c *Client) generationRequest(ctx context.Context, req Request) (*http.Request, error) {
	buf, err := json.Marshal(req.Body())
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/images/generations", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	return r, nil
}

func (c *Client) editRequest(ctx context.Context, req Request) (*http.Request, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	fields := map[string]string{}
	for k, v := range req.Body() {
		s, err := formValue(v)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", k, err)
		}
		fields[k] = s
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := w.WriteField(k, fields[k]); err != nil {
			return nil, err
		}
	}

	filename := req.Image.Filename
	if filename == "" {
		filename = "image.png"
	}
	contentType := req.Image.ContentType
	if contentType == "" {
		contentType = "image/png"
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename=%q`, filename))
	h.Set("Content-Type", contentType)
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(req.Image.Bytes); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/images/edits", &buf)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r, nil
}

// fetch downloads an image URL from a response. Relative URLs resolve
// against the base URL's origin. The API key is sent only to the API's
// own host.
func (c *Client) fetch(ctx context.Context, raw string) ([]byte, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, err
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse image url: %w", err)
	}
	u := base.ResolveReference(ref)
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if u.Host == base.Host {
		c.auth(r)
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return nil, fmt.Errorf("fetch image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("fetch image: %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return io.ReadAll(resp.Body)
}

func (c *Client) auth(r *http.Request) {
	if c.apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}

func setIf(m map[string]any, k, v string) {
	if v != "" {
		m[k] = v
	}
}

// formValue renders an extra_body value as a multipart form field:
// strings as-is, scalars with fmt, maps and lists as JSON.
func formValue(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case nil:
		return "", nil
	case map[string]any, []any:
		b, err := json.Marshal(t)
		return string(b), err
	default:
		return fmt.Sprint(t), nil
	}
}

// errorMessage extracts the message from an OpenAI-style error body,
// falling back to the raw (truncated) body.
func errorMessage(body []byte) string {
	var e struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != nil {
		switch t := e.Error.(type) {
		case string:
			return t
		case map[string]any:
			if msg, ok := t["message"].(string); ok {
				return msg
			}
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
