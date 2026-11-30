// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"bytes"
	"encoding/base64"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/k8s"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
)

// defaultPollInterval is used when no explicit interval is provided.
const defaultPollInterval = 10 * time.Second

// poolEntry holds a pod registry and its cancellation function for the
// background polling goroutine.
type poolEntry struct {
	registry *PodRegistry
	cancel   context.CancelFunc
}

// Router maps workflow names to pool ComfyUI endpoints with per-pod
// queue-depth-aware routing.
type Router struct {
	mu           sync.RWMutex
	workflowPool map[string]string     // workflow name -> pool name
	poolEntries  map[string]*poolEntry // pool name -> entry
	namespace    string
	logger       *slog.Logger
	httpClient   *http.Client
	resolver     DNSResolver
	pollInterval time.Duration
	workflows    map[string]json.RawMessage    // workflow name -> raw JSON (for warmup)
	warmupData   map[string]*config.WarmupData // workflow name -> warmup inputs (optional)

	// startCtx and startCancel control the overall lifecycle of Start().
	startCtx    context.Context
	startCancel context.CancelFunc
	started     bool
}

// NewRouter creates a Router that builds in-cluster service URLs within
// the given Kubernetes namespace.
func NewRouter(namespace string, logger *slog.Logger) *Router {
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	httpClient := &http.Client{
		Transport: otelhttp.NewTransport(transport),
		Timeout:   300 * time.Second,
	}

	return &Router{
		workflowPool: make(map[string]string),
		poolEntries:  make(map[string]*poolEntry),
		namespace:    namespace,
		logger:       logger,
		httpClient:   httpClient,
		resolver:     NewResolver(),
		pollInterval: defaultPollInterval,
	}
}

// SetResolver replaces the DNS resolver (for testing).
func (r *Router) SetResolver(resolver DNSResolver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolver = resolver
}

// HTTPClient returns the HTTP client used to create ComfyUI clients.
func (r *Router) HTTPClient() *http.Client {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.httpClient
}

// SetHTTPClient replaces the HTTP client used to create ComfyUI clients (for testing).
func (r *Router) SetHTTPClient(c *http.Client) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.httpClient = c
}

// SetWorkflows stores raw workflow JSON for pod warmup.
func (r *Router) SetWorkflows(workflows map[string]json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workflows = workflows
}

// SetWarmupData stores per-workflow warmup input data.
func (r *Router) SetWarmupData(data map[string]*config.WarmupData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warmupData = data
}

// SetPollInterval configures the background polling interval.
func (r *Router) SetPollInterval(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pollInterval = d
}

// Start begins background polling goroutines for all registered pools.
// Each pool gets a goroutine that runs UpdateFromDNS + PollQueueDepths on
// pollInterval. Blocks until ctx is cancelled.
func (r *Router) Start(ctx context.Context) {
	r.mu.Lock()
	r.startCtx, r.startCancel = context.WithCancel(ctx)
	r.started = true

	// Start polling for all currently registered pools.
	for name, entry := range r.poolEntries {
		if entry.cancel == nil {
			r.startPoolPollingLocked(name, entry)
		}
	}
	r.mu.Unlock()

	// Block until the parent context is cancelled.
	<-r.startCtx.Done()
}

// startPoolPollingLocked launches a background goroutine for the given pool.
// Must be called with r.mu held (at least read).
func (r *Router) startPoolPollingLocked(poolName string, entry *poolEntry) {
	poolCtx, poolCancel := context.WithCancel(r.startCtx)
	entry.cancel = poolCancel

	interval := r.pollInterval
	resolver := r.resolver

	r.logger.Info("starting background poll for pool",
		slog.String("pool", poolName),
		slog.Duration("interval", interval),
	)

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		// Run an initial poll immediately.
		entry.registry.UpdateFromDNS(poolCtx, resolver)
		entry.registry.PollQueueDepths(poolCtx, r.httpClient)

		for {
			select {
			case <-poolCtx.Done():
				return
			case <-ticker.C:
				entry.registry.UpdateFromDNS(poolCtx, resolver)
				entry.registry.PollQueueDepths(poolCtx, r.httpClient)
			}
		}
	}()
}

// poolServiceURL builds the headless Service DNS for a ComfyUI pool.
func (r *Router) poolServiceURL(poolName string) string {
	return fmt.Sprintf("http://%s%s.%s.svc.cluster.local:8188", k8s.ResourcePrefix, poolName, r.namespace)
}

// serviceHost extracts the hostname (without scheme/port) from a pool's
// service URL for DNS resolution.
func (r *Router) serviceHost(poolName string) string {
	return fmt.Sprintf("%s%s.%s.svc.cluster.local", k8s.ResourcePrefix, poolName, r.namespace)
}

// Update refreshes the routing table from current pool specs and manifests.
// Creates new PodRegistries for new pools, preserves existing registries for
// unchanged pools (to keep accumulated pod state), and removes registries for
// deleted pools.
func (r *Router) Update(pools []pool.PoolSpec, manifests map[string]*fingerprint.WorkflowManifest) {
	newWorkflowPool := make(map[string]string)

	// Build the set of pool names from the new specs.
	newPoolNames := make(map[string]struct{}, len(pools))
	for _, p := range pools {
		newPoolNames[p.Name] = struct{}{}

		// Map workflows declared in the pool spec.
		for _, wf := range p.Workflows {
			newWorkflowPool[wf] = p.Name
		}
	}

	// Note: We do NOT use manifests[].Pool for routing. The Pool field
	// on WorkflowManifest is the raw checkpoint name (set by the fingerprinter),
	// not the policy-assigned pool name. The pool spec's Workflows field is
	// the authoritative mapping, set by the policy engine.

	r.mu.Lock()
	defer r.mu.Unlock()

	// Remove entries for pools that no longer exist.
	for name, entry := range r.poolEntries {
		if _, exists := newPoolNames[name]; !exists {
			if entry.cancel != nil {
				entry.cancel()
			}
			r.logger.Info("removed pool registry",
				slog.String("pool", name),
			)
			delete(r.poolEntries, name)
		}
	}

	// Add new pools (preserve existing registries).
	for _, p := range pools {
		if _, exists := r.poolEntries[p.Name]; !exists {
			host := r.serviceHost(p.Name)
			entry := &poolEntry{
				registry: NewPodRegistry(p.Name, host, r.logger),
			}

			// Configure warmup: resolve the warmup workflow for this pool
			// (explicit override → pool class default → first alphabetically)
			// and set up a function that submits it on first pod discovery.
			if len(p.Workflows) > 0 && r.workflows != nil {
				warmupWorkflow := p.WarmupWorkflow
				if warmupWorkflow == "" {
					warmupWorkflow = p.Workflows[0] // backward-compat default
				}
				wfJSON, ok := r.workflows[warmupWorkflow]
				if !ok {
					r.logger.Warn("warmup workflow not found in pool, skipping warmup",
						slog.String("pool", p.Name),
						slog.String("warmup_workflow", warmupWorkflow),
					)
				} else {
					httpClient := r.httpClient
					logger := r.logger
					wd := r.warmupData[warmupWorkflow] // may be nil (no warmup data)
					entry.registry.SetWarmupFunc(func(ctx context.Context, podIP string) error {
						podURL := fmt.Sprintf("http://%s:8188", podIP)
						client := comfyui.NewClientWithHTTP(podURL, httpClient)

						// Prepare the workflow JSON, optionally applying warmup data.
						effectiveWF := wfJSON
						if wd != nil {
							// Upload input images to the pod first.
							for _, img := range wd.InputImages {
								imgData, err := base64.StdEncoding.DecodeString(img.DataBase64)
								if err != nil {
									return fmt.Errorf("decoding warmup image %s: %w", img.Filename, err)
								}
								storedName, err := client.UploadImage(ctx, img.Filename, bytes.NewReader(imgData))
								if err != nil {
									return fmt.Errorf("uploading warmup image %s: %w", img.Filename, err)
								}
								logger.Debug("uploaded warmup image",
									slog.String("pool", p.Name),
									slog.String("ip", podIP),
									slog.String("filename", storedName),
								)
							}

							// Merge input overrides into the workflow JSON.
							merged, err := mergeWarmupInputs(wfJSON, wd.Inputs)
							if err != nil {
								return fmt.Errorf("merging warmup inputs: %w", err)
							}
							effectiveWF = merged
						}

						logger.Info("submitting warmup prompt",
							slog.String("pool", p.Name),
							slog.String("ip", podIP),
							slog.String("workflow", warmupWorkflow),
							slog.Bool("has_warmup_data", wd != nil),
						)
						promptID, err := client.QueuePrompt(ctx, effectiveWF)
						if err != nil {
							return fmt.Errorf("submission failed: %w", err)
						}
						// Wait for warmup to complete by polling history.
						for {
							select {
							case <-ctx.Done():
								return fmt.Errorf("warmup timed out waiting for completion")
							case <-time.After(5 * time.Second):
							}
							hist, err := client.GetHistory(ctx, promptID)
							if err == nil && len(hist) > 0 {
								logger.Info("warmup prompt completed",
									slog.String("pool", p.Name),
									slog.String("ip", podIP),
								)
								return nil
							}
						}
					})
				}
			}

			r.poolEntries[p.Name] = entry

			// If Start() has been called, launch a polling goroutine.
			if r.started && r.startCtx.Err() == nil {
				r.startPoolPollingLocked(p.Name, entry)
			}

			r.logger.Info("registered pool registry",
				slog.String("pool", p.Name),
				slog.String("host", host),
			)
		}
	}

	r.workflowPool = newWorkflowPool

	r.logger.Info("routing table updated",
		slog.Int("pools", len(r.poolEntries)),
		slog.Int("workflows", len(newWorkflowPool)),
	)
}

// ClientForWorkflow returns a comfyui.Client for the best pod in the
// workflow's pool. Falls back to Service DNS if no pod data is available.
func (r *Router) ClientForWorkflow(ctx context.Context, workflowName string) (*comfyui.Client, error) {
	_, span := otel.Tracer("dispatcher").Start(ctx, "selectPod")
	defer span.End()

	r.mu.RLock()
	poolName, ok := r.workflowPool[workflowName]
	if !ok {
		r.mu.RUnlock()
		return nil, fmt.Errorf("no pool assigned for workflow %q", workflowName)
	}
	entry, ok := r.poolEntries[poolName]
	r.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("pool %q has no registry (workflow %q)", poolName, workflowName)
	}

	podIP := entry.registry.BestPodAndDebit()
	dnsFallback := podIP == ""

	span.SetAttributes(
		attribute.String("comfyui.pool", poolName),
		attribute.String("comfyui.pod_ip", podIP),
		attribute.Bool("comfyui.dns_fallback", dnsFallback),
	)

	if podIP != "" {
		podURL := fmt.Sprintf("http://%s:8188", podIP)
		r.logger.Debug("routing to pod",
			slog.String("workflow", workflowName),
			slog.String("pool", poolName),
			slog.String("pod_ip", podIP),
		)
		return comfyui.NewClientWithHTTP(podURL, r.httpClient), nil
	}

	// Fallback to headless Service DNS.
	serviceURL := r.poolServiceURL(poolName)
	r.logger.Debug("falling back to service DNS",
		slog.String("workflow", workflowName),
		slog.String("pool", poolName),
		slog.String("url", serviceURL),
	)
	return comfyui.NewClientWithHTTP(serviceURL, r.httpClient), nil
}

// ClientForPod returns a comfyui.Client for podIP, but only if podIP is a pod
// currently registered in the workflow's pool. It never falls back to another
// replica: a pinned fetch exists because the file is only on the pod that
// produced it. Callers pass a value that came back from a client, so this
// check is what stops the dispatcher from connecting to an arbitrary address.
func (r *Router) ClientForPod(workflowName, podIP string) (*comfyui.Client, error) {
	want := net.ParseIP(podIP)
	if want == nil {
		return nil, fmt.Errorf("pod %q is not an IP address", podIP)
	}

	r.mu.RLock()
	poolName, ok := r.workflowPool[workflowName]
	var entry *poolEntry
	if ok {
		entry, ok = r.poolEntries[poolName]
	}
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("no pool assigned for workflow %q", workflowName)
	}

	for _, pod := range entry.registry.Pods() {
		if ip := net.ParseIP(pod.IP); ip != nil && ip.Equal(want) {
			return comfyui.NewClientWithHTTP("http://"+net.JoinHostPort(pod.IP, "8188"), r.httpClient), nil
		}
	}
	return nil, fmt.Errorf("pod %s is not in pool %q for workflow %q", podIP, poolName, workflowName)
}

// PoolForWorkflow returns the pool name for a given workflow, or empty string
// if not found.
func (r *Router) PoolForWorkflow(workflowName string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.workflowPool[workflowName]
}

// mergeWarmupInputs overlays warmup input values onto a workflow JSON.
// The workflow is a map of nodeID → {class_type, inputs: {...}}. For each
// entry in overrides (keyed by nodeID), the corresponding node's inputs
// are patched with the override values.
func mergeWarmupInputs(wfJSON json.RawMessage, overrides map[string]map[string]any) (json.RawMessage, error) {
	var workflow map[string]map[string]any
	if err := json.Unmarshal(wfJSON, &workflow); err != nil {
		return nil, fmt.Errorf("parsing workflow JSON: %w", err)
	}

	for nodeID, fields := range overrides {
		node, ok := workflow[nodeID]
		if !ok {
			continue // node not in workflow — skip silently
		}
		inputs, ok := node["inputs"]
		if !ok {
			continue
		}
		inputMap, ok := inputs.(map[string]any)
		if !ok {
			continue
		}
		for field, value := range fields {
			inputMap[field] = value
		}
	}

	merged, err := json.Marshal(workflow)
	if err != nil {
		return nil, fmt.Errorf("marshaling merged workflow: %w", err)
	}
	return json.RawMessage(merged), nil
}

// PodEvent describes a lifecycle change for a single pod IP in a pool,
// as observed from EndpointSlice conditions.
type PodEvent struct {
	PoolName    string
	IP          string
	Serving     bool // endpoint is serving traffic
	Terminating bool // endpoint is terminating (preemption, scale-down, etc.)
}

// HandlePodEvent dispatches an EndpointSlice-derived event to the correct
// pool's PodRegistry. Unknown pool names are silently ignored (the
// EndpointSlice may belong to a pool that was removed between reconciles).
func (r *Router) HandlePodEvent(event PodEvent) {
	r.mu.RLock()
	entry, ok := r.poolEntries[event.PoolName]
	r.mu.RUnlock()

	if !ok {
		return
	}

	entry.registry.HandleEndpointEvent(event.IP, event.Serving, event.Terminating)
}

// Pools returns the current list of pool names, sorted alphabetically.
func (r *Router) Pools() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.poolEntries))
	for name := range r.poolEntries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// PoolRegistries returns a snapshot map of pool name to PodRegistry for
// inspection/debugging. The registries themselves are shared (not copies).
func (r *Router) PoolRegistries() map[string]*PodRegistry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make(map[string]*PodRegistry, len(r.poolEntries))
	for name, entry := range r.poolEntries {
		result[name] = entry.registry
	}
	return result
}
