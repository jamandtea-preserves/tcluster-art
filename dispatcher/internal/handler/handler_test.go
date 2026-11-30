// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/router"
)

// testWorkflow is a minimal ComfyUI workflow JSON for testing.
const testWorkflow = `{
	"1": {
		"class_type": "CheckpointLoaderSimple",
		"inputs": {"ckpt_name": "sd_xl_base_1.0.safetensors"}
	},
	"2": {
		"class_type": "KSampler",
		"inputs": {"seed": 42, "steps": 20}
	}
}`

func testDeps(t *testing.T, policyOverride string) Deps {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	workflows := map[string]json.RawMessage{
		"txt2img": json.RawMessage(testWorkflow),
		"img2img": json.RawMessage(testWorkflow),
	}

	manifests := map[string]*fingerprint.WorkflowManifest{
		"txt2img": {
			Name:            "txt2img",
			Checkpoint:      "sd_xl_base_1.0.safetensors",
			SecondaryModels: []string{},
			Loras:           []string{},
			PeakVRAMMib:     12000,
			VRAMSource:      "measured-test",
			Pool:            "sd-xl-base-1-0",
		},
		"img2img": {
			Name:            "img2img",
			Checkpoint:      "sd_xl_base_1.0.safetensors",
			SecondaryModels: []string{},
			Loras:           []string{},
			PeakVRAMMib:     12000,
			VRAMSource:      "measured-test",
			Pool:            "sd-xl-base-1-0",
		},
	}

	policyStr := "single"
	if policyOverride != "" {
		policyStr = policyOverride
	}
	poolCfg := &config.PoolConfig{
		Policy:      policyStr,
		MinReplicas: 1,
		MaxReplicas: 3,
	}

	advisor := pool.ComputeAll(manifests, poolCfg)
	active := pool.ActivePools(manifests, poolCfg)

	rtr := router.NewRouter("test-ns", logger)
	rtr.Update(active, manifests)

	return Deps{
		Router:     rtr,
		Workflows:  func() map[string]json.RawMessage { return workflows },
		Manifests:  func() map[string]*fingerprint.WorkflowManifest { return manifests },
		Advisor:    func() *pool.AdvisorResponse { return &advisor },
		PoolSpecs:  func() []pool.PoolSpec { return active },
		PoolConfig: func() *config.PoolConfig { return poolCfg },
		Logger:     logger,
	}
}

func TestHealthz(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Errorf("expected status ok, got %q", body["status"])
	}
}

func TestListWorkflows(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/workflows")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var workflows []WorkflowInfo
	if err := json.NewDecoder(resp.Body).Decode(&workflows); err != nil {
		t.Fatal(err)
	}
	if len(workflows) != 2 {
		t.Errorf("expected 2 workflows, got %d", len(workflows))
	}
	// Check sorted order.
	if workflows[0].Name != "img2img" {
		t.Errorf("expected first workflow img2img, got %q", workflows[0].Name)
	}
	if workflows[1].Name != "txt2img" {
		t.Errorf("expected second workflow txt2img, got %q", workflows[1].Name)
	}
}

func TestPoolAdvisor(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/pool-advisor")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var advisor pool.AdvisorResponse
	if err := json.NewDecoder(resp.Body).Decode(&advisor); err != nil {
		t.Fatal(err)
	}
	if advisor.ActivePolicy != "single" {
		t.Errorf("expected active_policy single, got %q", advisor.ActivePolicy)
	}
	if len(advisor.Workflows) != 2 {
		t.Errorf("expected 2 workflows in advisor, got %d", len(advisor.Workflows))
	}
	if len(advisor.Policies) == 0 {
		t.Error("expected policies map to be non-empty")
	}
}

func TestListPools(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/pools")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var pools []PoolStatus
	if err := json.NewDecoder(resp.Body).Decode(&pools); err != nil {
		t.Fatal(err)
	}
	if len(pools) == 0 {
		t.Error("expected at least one pool")
	}
	// Single policy produces a pool named "default".
	if pools[0].Name != "default" {
		t.Errorf("expected pool name default, got %q", pools[0].Name)
	}
}

func TestSubmitPrompt(t *testing.T) {
	tests := []struct {
		name           string
		workflow       string
		policy         string
		body           string
		expectedStatus int
		expectedError  string
	}{
		{
			name:           "unknown workflow returns 404",
			workflow:       "nonexistent",
			policy:         "single",
			body:           `{"inputs":{}}`,
			expectedStatus: http.StatusNotFound,
			expectedError:  "workflow not found: nonexistent",
		},
		{
			name:           "policy none returns 503",
			workflow:       "txt2img",
			policy:         "none",
			body:           `{"inputs":{}}`,
			expectedStatus: http.StatusServiceUnavailable,
			expectedError:  "no pools configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := testDeps(t, tt.policy)
			srv := httptest.NewServer(New(deps))
			defer srv.Close()

			resp, err := http.Post(
				srv.URL+"/workflows/"+tt.workflow+"/prompt",
				"application/json",
				strings.NewReader(tt.body),
			)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.expectedStatus {
				t.Errorf("expected status %d, got %d", tt.expectedStatus, resp.StatusCode)
			}

			var errResp ErrorResponse
			if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
				t.Fatal(err)
			}
			if errResp.Error != tt.expectedError {
				t.Errorf("expected error %q, got %q", tt.expectedError, errResp.Error)
			}
		})
	}
}

func TestGetHistoryUnknownWorkflow(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/workflows/nonexistent/history/abc123")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", resp.StatusCode)
	}
}

func TestGetOutputUnknownWorkflow(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/workflows/nonexistent/output/image.png")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", resp.StatusCode)
	}
}

// recordingTransport routes every request to a single fake ComfyUI server
// and records the original Host the request was sent to, so tests can assert
// which pod the dispatcher chose to talk to.
type recordingTransport struct {
	targetURL string
	mu        sync.Mutex
	hosts     []string
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.hosts = append(t.hosts, req.URL.Host)
	t.mu.Unlock()
	target, _ := url.Parse(t.targetURL)
	req.URL.Scheme = target.Scheme
	req.URL.Host = target.Host
	return http.DefaultTransport.RoundTrip(req)
}

// TestGetOutputPinnedPod verifies that when ?pod=<ip> is supplied the
// dispatcher fetches from that exact pod instead of resolving via the
// router. This is the fix for the silent-corruption bug described in
// design doc 014 §1 — on a multi-replica pool, re-resolving could land on
// a sibling pod that holds a same-named file from an earlier run.
func TestGetOutputPinnedPod(t *testing.T) {
	fakeComfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/view") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("pinned-pod-bytes"))
	}))
	defer fakeComfy.Close()

	deps := testDeps(t, "")
	rt := &recordingTransport{targetURL: fakeComfy.URL}
	deps.Router.SetHTTPClient(&http.Client{Transport: rt})
	deps.Router.HandlePodEvent(router.PodEvent{
		PoolName: deps.Router.PoolForWorkflow("img2img"),
		IP:       "10.0.177.203",
		Serving:  true,
	})

	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/workflows/img2img/output/result_00001_.png?pod=10.0.177.203")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(body))
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "pinned-pod-bytes" {
		t.Errorf("unexpected body: %q", string(body))
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.hosts) != 1 {
		t.Fatalf("expected exactly 1 outbound request, got %d: %v", len(rt.hosts), rt.hosts)
	}
	// Must be the pinned IP, NOT the service DNS or another pod.
	if rt.hosts[0] != "10.0.177.203:8188" {
		t.Errorf("expected outbound to 10.0.177.203:8188 (pinned), got %q", rt.hosts[0])
	}
}

// TestGetOutputNoPodParamUsesRouter verifies backward compatibility: when
// ?pod= is absent the handler keeps the pre-fix behavior of routing via
// Router.ClientForWorkflow. Older clients without the pinning change
// must continue to work against a new dispatcher.
func TestGetOutputNoPodParamUsesRouter(t *testing.T) {
	fakeComfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("router-bytes"))
	}))
	defer fakeComfy.Close()

	deps := testDeps(t, "")
	rt := &recordingTransport{targetURL: fakeComfy.URL}
	deps.Router.SetHTTPClient(&http.Client{Transport: rt})

	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/workflows/img2img/output/result_00001_.png")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.hosts) != 1 {
		t.Fatalf("expected exactly 1 outbound request, got %d", len(rt.hosts))
	}
	// Without ?pod=, the test router with no live pods falls back to the
	// pool's Service DNS — assert we did NOT pin to an arbitrary IP.
	if strings.HasPrefix(rt.hosts[0], "10.") {
		t.Errorf("expected service-DNS host, got pinned-looking IP %q", rt.hosts[0])
	}
}

// TestGetOutputInvalidPodParam verifies that malformed ?pod= values are
// rejected with 400. Without this, the value would flow into the URL the
// dispatcher constructs, which is a thin SSRF surface even though the
// dispatcher runs in-cluster.
func TestGetOutputInvalidPodParam(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	bad := []string{
		"http://evil.example.com",
		"evil.example.com",
		"10.0.0.1/../etc/passwd",
		"10.0.0.1 10.0.0.2",
		"10.0.0.1?foo=bar",
	}
	for _, v := range bad {
		t.Run(v, func(t *testing.T) {
			resp, err := http.Get(srv.URL + "/workflows/img2img/output/x.png?pod=" + url.QueryEscape(v))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("expected 400 for pod=%q, got %d", v, resp.StatusCode)
			}
		})
	}
}

// TestGetOutputPodNotInPool verifies that a well-formed ?pod= IP that is not
// a registered pod of the workflow's pool is refused, with no outbound
// request: the dispatcher must not connect to an address the caller chose,
// and must not fall back to another replica.
func TestGetOutputPodNotInPool(t *testing.T) {
	deps := testDeps(t, "")
	rt := &recordingTransport{targetURL: "http://127.0.0.1:1"}
	deps.Router.SetHTTPClient(&http.Client{Transport: rt})
	deps.Router.HandlePodEvent(router.PodEvent{
		PoolName: deps.Router.PoolForWorkflow("img2img"),
		IP:       "10.0.177.203",
		Serving:  true,
	})

	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	for _, v := range []string{"10.0.177.204", "169.254.169.254", "127.0.0.1"} {
		resp, err := http.Get(srv.URL + "/workflows/img2img/output/x.png?pod=" + url.QueryEscape(v))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("pod=%s: expected 404, got %d", v, resp.StatusCode)
		}
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.hosts) != 0 {
		t.Errorf("expected no outbound requests, got %v", rt.hosts)
	}
}

// TestCreateJobRejectsPinPod verifies that the removed pin_pod field is
// refused rather than silently ignored.
func TestCreateJobRejectsPinPod(t *testing.T) {
	deps := testDeps(t, "")
	deps.EnableJobsAPI = true // registers the jobs routes; the store is not reached
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("workflow", "img2img")
	mw.WriteField("inputs", "{}")
	mw.WriteField("pin_pod", "169.254.169.254")
	mw.Close()

	resp, err := http.Post(srv.URL+"/v1/jobs", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 400, got %d: %s", resp.StatusCode, body)
	}
}

func TestIsValidPinPod(t *testing.T) {
	good := []string{"10.0.177.203", "127.0.0.1", "::1"}
	bad := []string{"", "evil.example.com", "http://10.0.0.1", "10.0.0.1/x", "10.0.0.1?x=y", "10.0.0.1 ", "  ", "10.0.177.203:8188", "[::1]:8188", strings.Repeat("1", 100)}
	for _, v := range good {
		if !isValidPinPod(v) {
			t.Errorf("expected %q to be valid", v)
		}
	}
	for _, v := range bad {
		if isValidPinPod(v) {
			t.Errorf("expected %q to be invalid", v)
		}
	}
}

func TestListPoolsNonePolicy(t *testing.T) {
	deps := testDeps(t, "none")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/pools")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var pools []PoolStatus
	if err := json.NewDecoder(resp.Body).Decode(&pools); err != nil {
		t.Fatal(err)
	}
	if len(pools) != 0 {
		t.Errorf("expected 0 pools for none policy, got %d", len(pools))
	}
}

func TestContentTypeJSON(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	endpoints := []string{"/healthz", "/workflows", "/pool-advisor", "/pools"}
	for _, ep := range endpoints {
		t.Run(ep, func(t *testing.T) {
			resp, err := http.Get(srv.URL + ep)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			ct := resp.Header.Get("Content-Type")
			if ct != "application/json" {
				t.Errorf("expected Content-Type application/json, got %q", ct)
			}
		})
	}
}

// makeMultipartImage creates a multipart/form-data body with an "image" field.
func makeMultipartImage(t *testing.T, filename string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("image", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return &buf, w.FormDataContentType()
}

func TestUploadImage(t *testing.T) {
	tests := []struct {
		name           string
		workflow       string
		policy         string
		expectedStatus int
		expectedError  string
	}{
		{
			name:           "unknown workflow returns 404",
			workflow:       "nonexistent",
			policy:         "single",
			expectedStatus: http.StatusNotFound,
			expectedError:  "workflow not found: nonexistent",
		},
		{
			name:           "policy none returns 503",
			workflow:       "img2img",
			policy:         "none",
			expectedStatus: http.StatusServiceUnavailable,
			expectedError:  "no pools configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := testDeps(t, tt.policy)
			srv := httptest.NewServer(New(deps))
			defer srv.Close()

			body, contentType := makeMultipartImage(t, "test.png", []byte("fake-png-data"))
			resp, err := http.Post(
				srv.URL+"/workflows/"+tt.workflow+"/upload",
				contentType,
				body,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.expectedStatus {
				t.Errorf("expected status %d, got %d", tt.expectedStatus, resp.StatusCode)
			}

			var errResp ErrorResponse
			if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
				t.Fatal(err)
			}
			if errResp.Error != tt.expectedError {
				t.Errorf("expected error %q, got %q", tt.expectedError, errResp.Error)
			}
		})
	}
}

func TestUploadImageMissingField(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	// Send a multipart form without an "image" field.
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("other", "value")
	w.Close()

	resp, err := http.Post(
		srv.URL+"/workflows/img2img/upload",
		w.FormDataContentType(),
		&buf,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", resp.StatusCode)
	}

	var errResp ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errResp.Error, "missing image field") {
		t.Errorf("expected error about missing image field, got %q", errResp.Error)
	}
}

func TestUploadImageInvalidContentType(t *testing.T) {
	deps := testDeps(t, "")
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	// Send a plain JSON body instead of multipart.
	resp, err := http.Post(
		srv.URL+"/workflows/img2img/upload",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", resp.StatusCode)
	}

	var errResp ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errResp.Error, "invalid multipart form") {
		t.Errorf("expected error about invalid multipart form, got %q", errResp.Error)
	}
}

// redirectTransport redirects all HTTP requests to a target server URL,
// useful for routing comfyui.Client calls to a fake ComfyUI in tests.
type redirectTransport struct {
	targetURL string
}

func (t *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	target, _ := url.Parse(t.targetURL)
	req.URL.Scheme = target.Scheme
	req.URL.Host = target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestUploadImageHappyPath(t *testing.T) {
	// Spin up a fake ComfyUI server that accepts /upload/image.
	var receivedFilename string
	fakeComfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/upload/image" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, header, err := r.FormFile("image")
		if err != nil {
			http.Error(w, "missing image", http.StatusBadRequest)
			return
		}
		receivedFilename = header.Filename
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"name":      "comfy_" + header.Filename,
			"subfolder": "",
			"type":      "input",
		})
	}))
	defer fakeComfy.Close()

	// Build deps with a router that routes to the fake ComfyUI.
	deps := testDeps(t, "")
	deps.Router.SetHTTPClient(&http.Client{
		Transport: &redirectTransport{targetURL: fakeComfy.URL},
	})

	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	// Upload an image via the dispatcher.
	body, contentType := makeMultipartImage(t, "drawing.png", []byte("fake-png-data"))
	resp, err := http.Post(
		srv.URL+"/workflows/img2img/upload",
		contentType,
		body,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected status 200, got %d: %s", resp.StatusCode, string(respBody))
	}

	var result map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}

	if result["name"] != "comfy_drawing.png" {
		t.Errorf("expected name comfy_drawing.png, got %q", result["name"])
	}
	if result["type"] != "input" {
		t.Errorf("expected type input, got %q", result["type"])
	}
	if receivedFilename != "drawing.png" {
		t.Errorf("fake ComfyUI received filename %q, expected drawing.png", receivedFilename)
	}
}
