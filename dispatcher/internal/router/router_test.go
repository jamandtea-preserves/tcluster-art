// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// ---------------------------------------------------------------------------
// mockResolver implements DNSResolver for tests.
// ---------------------------------------------------------------------------

type mockResolver struct {
	mu  sync.Mutex
	ips map[string][]string // hostname -> IPs
}

func (m *mockResolver) ResolveIPs(_ context.Context, hostname string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ips, ok := m.ips[hostname]; ok {
		result := make([]string, len(ips))
		copy(result, ips)
		sort.Strings(result)
		return result, nil
	}
	return nil, fmt.Errorf("no DNS entry for %s", hostname)
}

func (m *mockResolver) setIPs(hostname string, ips []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ips[hostname] = ips
}

// ---------------------------------------------------------------------------
// Existing test behaviours (preserved).
// ---------------------------------------------------------------------------

func TestUpdate_SinglePool(t *testing.T) {
	r := NewRouter("default", testLogger())
	pools := []pool.PoolSpec{
		{
			Name:      "sdxl",
			Workflows: []string{"txt2img"},
		},
	}
	manifests := map[string]*fingerprint.WorkflowManifest{}

	r.Update(pools, manifests)

	client, err := r.ClientForWorkflow(context.Background(), "txt2img")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// No DNS data, so falls back to headless Service URL.
	wantURL := "http://cfy-sdxl.default.svc.cluster.local:8188"
	if got := client.PoolURL(); got != wantURL {
		t.Errorf("PoolURL() = %q, want %q", got, wantURL)
	}
}

func TestUpdate_MultiplePools(t *testing.T) {
	r := NewRouter("prod", testLogger())

	pools := []pool.PoolSpec{
		{
			Name:      "sdxl",
			Workflows: []string{"txt2img-xl", "upscale"},
		},
		{
			Name:      "sd15",
			Workflows: []string{"txt2img-15", "img2img-15"},
		},
	}
	manifests := map[string]*fingerprint.WorkflowManifest{}

	r.Update(pools, manifests)

	tests := []struct {
		workflow string
		wantPool string
	}{
		{"txt2img-xl", "sdxl"},
		{"txt2img-15", "sd15"},
		{"img2img-15", "sd15"},
		{"upscale", "sdxl"},
	}

	for _, tt := range tests {
		t.Run(tt.workflow, func(t *testing.T) {
			client, err := r.ClientForWorkflow(context.Background(), tt.workflow)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			wantURL := "http://cfy-" + tt.wantPool + ".prod.svc.cluster.local:8188"
			if got := client.PoolURL(); got != wantURL {
				t.Errorf("PoolURL() = %q, want %q", got, wantURL)
			}
		})
	}
}

func TestClientForWorkflow_UnknownWorkflow(t *testing.T) {
	r := NewRouter("default", testLogger())
	pools := []pool.PoolSpec{
		{Name: "sdxl", Workflows: []string{"txt2img"}},
	}
	r.Update(pools, nil)

	_, err := r.ClientForWorkflow(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("expected error for unknown workflow, got nil")
	}
}

func TestUpdate_ReplacesOldRoutingTable(t *testing.T) {
	r := NewRouter("default", testLogger())

	// First update: workflow mapped to pool-a.
	r.Update(
		[]pool.PoolSpec{{Name: "pool-a", Workflows: []string{"wf1"}}},
		nil,
	)
	p := r.PoolForWorkflow("wf1")
	if p != "pool-a" {
		t.Fatalf("after first update, PoolForWorkflow(wf1) = %q, want pool-a", p)
	}

	// Second update: workflow mapped to pool-b; pool-a is gone.
	r.Update(
		[]pool.PoolSpec{{Name: "pool-b", Workflows: []string{"wf1"}}},
		nil,
	)
	p = r.PoolForWorkflow("wf1")
	if p != "pool-b" {
		t.Fatalf("after second update, PoolForWorkflow(wf1) = %q, want pool-b", p)
	}

	// Old pool should be gone.
	pools := r.Pools()
	for _, name := range pools {
		if name == "pool-a" {
			t.Fatal("pool-a should not exist after second update")
		}
	}
}

func TestPoolForWorkflow(t *testing.T) {
	r := NewRouter("ns", testLogger())
	r.Update(
		[]pool.PoolSpec{{Name: "alpha", Workflows: []string{"w1", "w2", "w3"}}},
		map[string]*fingerprint.WorkflowManifest{},
	)

	tests := []struct {
		workflow string
		want     string
	}{
		{"w1", "alpha"},
		{"w2", "alpha"},
		{"w3", "alpha"},
		{"unknown", ""},
	}

	for _, tt := range tests {
		t.Run(tt.workflow, func(t *testing.T) {
			if got := r.PoolForWorkflow(tt.workflow); got != tt.want {
				t.Errorf("PoolForWorkflow(%q) = %q, want %q", tt.workflow, got, tt.want)
			}
		})
	}
}

func TestPools(t *testing.T) {
	r := NewRouter("default", testLogger())
	r.Update(
		[]pool.PoolSpec{
			{Name: "charlie"},
			{Name: "alpha"},
			{Name: "bravo"},
		},
		nil,
	)

	got := r.Pools()
	want := []string{"alpha", "bravo", "charlie"}
	if len(got) != len(want) {
		t.Fatalf("Pools() returned %d items, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Pools()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestConcurrentReadSafety(t *testing.T) {
	r := NewRouter("default", testLogger())
	r.Update(
		[]pool.PoolSpec{{Name: "pool1", Workflows: []string{"wf1"}}},
		nil,
	)

	const goroutines = 50
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines + 1)

	// Writer goroutine: repeatedly calls Update.
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			r.Update(
				[]pool.PoolSpec{{Name: "pool1", Workflows: []string{"wf1"}}},
				nil,
			)
		}
	}()

	// Reader goroutines: repeatedly call ClientForWorkflow and Pools.
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				_, _ = r.ClientForWorkflow(context.Background(), "wf1")
				_ = r.PoolForWorkflow("wf1")
				_ = r.Pools()
			}
		}()
	}

	wg.Wait()
	// If we get here without a data race, the test passes.
	// Run with -race to verify.
}

func TestPoolSpecIsAuthoritative(t *testing.T) {
	r := NewRouter("default", testLogger())

	// Pool spec says wf1 belongs to pool-a.
	// Manifest Pool field is the raw checkpoint name (not a pool name).
	// Pool spec is authoritative — manifest Pool is ignored for routing.
	pools := []pool.PoolSpec{
		{Name: "pool-a", Workflows: []string{"wf1"}},
		{Name: "pool-b"},
	}
	manifests := map[string]*fingerprint.WorkflowManifest{
		"wf1": {Pool: "some-checkpoint.safetensors"},
	}

	r.Update(pools, manifests)

	got := r.PoolForWorkflow("wf1")
	if got != "pool-a" {
		t.Errorf("PoolForWorkflow(wf1) = %q, want pool-a (pool spec is authoritative)", got)
	}
}

// ---------------------------------------------------------------------------
// New tests: PodRegistry
// ---------------------------------------------------------------------------

func TestPodRegistry_BestPod_LeastLoaded(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	now := time.Now()

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", QueueSize: 5, Healthy: true, LastPoll: now}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", QueueSize: 1, Healthy: true, LastPoll: now}
	pr.pods["10.0.0.3"] = &PodState{IP: "10.0.0.3", QueueSize: 3, Healthy: true, LastPoll: now}
	pr.mu.Unlock()

	got := pr.BestPod()
	if got != "10.0.0.2" {
		t.Errorf("BestPod() = %q, want 10.0.0.2 (least loaded)", got)
	}
}

func TestPodRegistry_BestPod_TieBreakByIP(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	now := time.Now()

	pr.mu.Lock()
	pr.pods["10.0.0.3"] = &PodState{IP: "10.0.0.3", QueueSize: 2, Healthy: true, LastPoll: now}
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", QueueSize: 2, Healthy: true, LastPoll: now}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", QueueSize: 2, Healthy: true, LastPoll: now}
	pr.mu.Unlock()

	got := pr.BestPod()
	if got != "10.0.0.1" {
		t.Errorf("BestPod() = %q, want 10.0.0.1 (tie-break by IP)", got)
	}
}

func TestPodRegistry_BestPod_SkipsUnhealthy(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	now := time.Now()

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", QueueSize: 0, Healthy: false, LastPoll: now}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", QueueSize: 5, Healthy: true, LastPoll: now}
	pr.mu.Unlock()

	got := pr.BestPod()
	if got != "10.0.0.2" {
		t.Errorf("BestPod() = %q, want 10.0.0.2 (unhealthy pod should be skipped)", got)
	}
}

func TestPodRegistry_BestPod_AllUnhealthy(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: false}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: false}
	pr.mu.Unlock()

	got := pr.BestPod()
	if got != "" {
		t.Errorf("BestPod() = %q, want empty string when all pods are unhealthy", got)
	}
}

func TestPodRegistry_BestPod_NoPods(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	got := pr.BestPod()
	if got != "" {
		t.Errorf("BestPod() = %q, want empty string when no pods", got)
	}
}

func TestPodRegistry_BestPod_RoundRobinFallback(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	// Healthy pods with no queue data (LastPoll is zero).
	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: true}
	pr.pods["10.0.0.3"] = &PodState{IP: "10.0.0.3", Healthy: true}
	pr.mu.Unlock()

	// After sorting: 10.0.0.1, 10.0.0.2, 10.0.0.3
	// Round-robin: call 1 -> idx 0, call 2 -> idx 1, call 3 -> idx 2, call 4 -> idx 0
	seen := make(map[string]int)
	for i := 0; i < 6; i++ {
		ip := pr.BestPod()
		if ip == "" {
			t.Fatalf("BestPod() returned empty on call %d", i)
		}
		seen[ip]++
	}

	// Each pod should be selected exactly 2 times in 6 calls.
	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		if seen[ip] != 2 {
			t.Errorf("pod %s selected %d times, want 2", ip, seen[ip])
		}
	}
}

func TestPodRegistry_BestPod_StaleDataIgnored(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	staleTime := time.Now().Add(-60 * time.Second) // well beyond 30s threshold

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", QueueSize: 0, Healthy: true, LastPoll: staleTime}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", QueueSize: 10, Healthy: true, LastPoll: staleTime}
	pr.mu.Unlock()

	// Both pods have stale data, so should fall back to round-robin
	// rather than picking 10.0.0.1 by queue depth.
	results := make(map[string]bool)
	for i := 0; i < 4; i++ {
		ip := pr.BestPod()
		results[ip] = true
	}
	// Round-robin should hit both pods.
	if len(results) != 2 {
		t.Errorf("expected round-robin across 2 pods, got selections from %d pods", len(results))
	}
}

func TestPodRegistry_UpdateFromDNS(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())
	resolver := &mockResolver{
		ips: map[string][]string{
			"test.svc": {"10.0.0.1", "10.0.0.2", "10.0.0.3"},
		},
	}

	ctx := context.Background()

	// Initial update: should add all three pods.
	pr.UpdateFromDNS(ctx, resolver)

	pods := pr.Pods()
	if len(pods) != 3 {
		t.Fatalf("expected 3 pods after DNS update, got %d", len(pods))
	}
	for _, pod := range pods {
		if !pod.Healthy {
			t.Errorf("new pod %s should be healthy", pod.IP)
		}
	}

	// Remove one IP, add a new one.
	resolver.setIPs("test.svc", []string{"10.0.0.2", "10.0.0.3", "10.0.0.4"})
	pr.UpdateFromDNS(ctx, resolver)

	pods = pr.Pods()
	if len(pods) != 3 {
		t.Fatalf("expected 3 pods after second DNS update, got %d", len(pods))
	}

	podIPs := make(map[string]bool)
	for _, pod := range pods {
		podIPs[pod.IP] = true
	}
	if podIPs["10.0.0.1"] {
		t.Error("10.0.0.1 should have been removed")
	}
	if !podIPs["10.0.0.4"] {
		t.Error("10.0.0.4 should have been added")
	}
}

func TestPodRegistry_UpdateFromDNS_PreservesExistingState(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())
	resolver := &mockResolver{
		ips: map[string][]string{
			"test.svc": {"10.0.0.1", "10.0.0.2"},
		},
	}

	ctx := context.Background()
	pr.UpdateFromDNS(ctx, resolver)

	// Simulate poll data for 10.0.0.1.
	pr.mu.Lock()
	pr.pods["10.0.0.1"].QueueSize = 7
	pr.pods["10.0.0.1"].LastPoll = time.Now()
	pr.mu.Unlock()

	// Re-run DNS update with the same IPs.
	pr.UpdateFromDNS(ctx, resolver)

	pr.mu.RLock()
	defer pr.mu.RUnlock()
	if pr.pods["10.0.0.1"].QueueSize != 7 {
		t.Errorf("QueueSize was reset to %d, expected 7 (state should be preserved)", pr.pods["10.0.0.1"].QueueSize)
	}
}

func TestPodRegistry_UpdateFromDNS_ResolutionFailure(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	// Pre-populate a pod.
	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true}
	pr.mu.Unlock()

	// Resolver that always fails.
	resolver := &mockResolver{ips: map[string][]string{}}
	pr.UpdateFromDNS(context.Background(), resolver)

	// Existing pods should be preserved on DNS failure.
	pods := pr.Pods()
	if len(pods) != 1 {
		t.Fatalf("expected 1 pod preserved after DNS failure, got %d", len(pods))
	}
	if pods[0].IP != "10.0.0.1" {
		t.Errorf("expected pod 10.0.0.1 preserved, got %s", pods[0].IP)
	}
}

func TestPodRegistry_Pods_Snapshot(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	pr.mu.Lock()
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", QueueSize: 3, Healthy: true}
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", QueueSize: 1, Healthy: false}
	pr.mu.Unlock()

	pods := pr.Pods()
	if len(pods) != 2 {
		t.Fatalf("expected 2 pods, got %d", len(pods))
	}
	// Should be sorted by IP.
	if pods[0].IP != "10.0.0.1" || pods[1].IP != "10.0.0.2" {
		t.Errorf("Pods() not sorted: got %s, %s", pods[0].IP, pods[1].IP)
	}
}

// ---------------------------------------------------------------------------
// New tests: Router with mock resolver
// ---------------------------------------------------------------------------

func TestRouter_WithMockResolver(t *testing.T) {
	// Set up mock ComfyUI /queue servers for two "pods".
	pod1Handler := http.NewServeMux()
	pod1Handler.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"queue_running": []json.RawMessage{json.RawMessage(`[1,"id1",{},[],{}]`)},
			"queue_pending": []json.RawMessage{
				json.RawMessage(`[2,"id2",{},[],{}]`),
				json.RawMessage(`[3,"id3",{},[],{}]`),
			},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})
	pod1Server := httptest.NewServer(pod1Handler)
	defer pod1Server.Close()

	pod2Handler := http.NewServeMux()
	pod2Handler.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"queue_running": []json.RawMessage{},
			"queue_pending": []json.RawMessage{json.RawMessage(`[1,"id1",{},[],{}]`)},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})
	pod2Server := httptest.NewServer(pod2Handler)
	defer pod2Server.Close()

	// Extract the host:port for each test server.
	pod1Addr := pod1Server.Listener.Addr().String() // e.g. "127.0.0.1:12345"
	pod2Addr := pod2Server.Listener.Addr().String()

	logger := testLogger()
	r := NewRouter("default", logger)

	// We need to manually set up pod registries that point at our test
	// servers rather than relying on the standard "http://{ip}:8188" URL
	// format. To test the full flow, we'll:
	// 1. Set up the router with pools
	// 2. Manually populate pod registries
	// 3. Verify BestPod selection

	pools := []pool.PoolSpec{
		{Name: "sdxl", Workflows: []string{"txt2img"}},
	}
	r.Update(pools, nil)

	// Access the registry and manually add pods with poll data.
	registries := r.PoolRegistries()
	registry := registries["sdxl"]
	if registry == nil {
		t.Fatal("expected registry for pool sdxl")
	}

	// Manually poll the test servers using comfyui client.
	ctx := context.Background()

	client1 := httptest.NewServer(pod1Handler).Client()
	_ = client1
	client2 := httptest.NewServer(pod2Handler).Client()
	_ = client2

	// Simulate what PollQueueDepths does: query each pod and update state.
	// Pod 1 has queue size 3 (1 running + 2 pending).
	// Pod 2 has queue size 1 (0 running + 1 pending).
	now := time.Now()

	registry.mu.Lock()
	registry.pods[pod1Addr] = &PodState{
		IP:        pod1Addr,
		QueueSize: 3,
		Healthy:   true,
		LastPoll:  now,
	}
	registry.pods[pod2Addr] = &PodState{
		IP:        pod2Addr,
		QueueSize: 1,
		Healthy:   true,
		LastPoll:  now,
	}
	registry.mu.Unlock()

	// BestPod should select pod2 (least loaded).
	bestIP := registry.BestPod()
	if bestIP != pod2Addr {
		t.Errorf("BestPod() = %q, want %q (least loaded)", bestIP, pod2Addr)
	}

	// ClientForWorkflow should return a client pointing at the best pod.
	gotClient, err := r.ClientForWorkflow(context.Background(), "txt2img")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantURL := fmt.Sprintf("http://%s:8188", pod2Addr)
	if gotClient.PoolURL() != wantURL {
		t.Errorf("ClientForWorkflow() returned client with URL %q, want %q", gotClient.PoolURL(), wantURL)
	}

	_ = ctx
}

func TestRouter_WithMockResolver_DNSFlow(t *testing.T) {
	logger := testLogger()
	r := NewRouter("default", logger)

	resolver := &mockResolver{
		ips: map[string][]string{
			"cfy-sdxl.default.svc.cluster.local": {"10.0.0.1", "10.0.0.2"},
		},
	}
	r.SetResolver(resolver)

	pools := []pool.PoolSpec{
		{Name: "sdxl", Workflows: []string{"txt2img"}},
	}
	r.Update(pools, nil)

	// Manually trigger DNS update on the registry.
	registries := r.PoolRegistries()
	registry := registries["sdxl"]
	if registry == nil {
		t.Fatal("expected registry for pool sdxl")
	}

	registry.UpdateFromDNS(context.Background(), resolver)

	pods := registry.Pods()
	if len(pods) != 2 {
		t.Fatalf("expected 2 pods after DNS update, got %d", len(pods))
	}

	// Without poll data, BestPod should round-robin across healthy pods.
	ip1 := registry.BestPod()
	ip2 := registry.BestPod()
	if ip1 == "" || ip2 == "" {
		t.Fatal("BestPod() should not return empty when healthy pods exist")
	}
	if ip1 == ip2 {
		t.Errorf("round-robin should return different pods on consecutive calls, got %s both times", ip1)
	}
}

func TestRouter_UpdatePreservesExistingRegistries(t *testing.T) {
	logger := testLogger()
	r := NewRouter("default", logger)

	pools := []pool.PoolSpec{
		{Name: "pool-a", Workflows: []string{"wf1"}},
		{Name: "pool-b", Workflows: []string{"wf2"}},
	}
	r.Update(pools, nil)

	// Add pod data to pool-a's registry.
	registries := r.PoolRegistries()
	registryA := registries["pool-a"]
	registryA.mu.Lock()
	registryA.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", QueueSize: 5, Healthy: true, LastPoll: time.Now()}
	registryA.mu.Unlock()

	// Update again, keeping pool-a but removing pool-b and adding pool-c.
	pools2 := []pool.PoolSpec{
		{Name: "pool-a", Workflows: []string{"wf1"}},
		{Name: "pool-c", Workflows: []string{"wf3"}},
	}
	r.Update(pools2, nil)

	// Pool-a's registry should be preserved with pod data.
	registries2 := r.PoolRegistries()
	registryA2 := registries2["pool-a"]
	if registryA2 == nil {
		t.Fatal("pool-a registry should be preserved")
	}
	registryA2.mu.RLock()
	pod, ok := registryA2.pods["10.0.0.1"]
	registryA2.mu.RUnlock()
	if !ok {
		t.Fatal("pod 10.0.0.1 should be preserved in pool-a")
	}
	if pod.QueueSize != 5 {
		t.Errorf("pod QueueSize = %d, want 5 (should be preserved)", pod.QueueSize)
	}

	// Pool-b should be gone.
	if registries2["pool-b"] != nil {
		t.Error("pool-b should have been removed")
	}

	// Pool-c should exist.
	if registries2["pool-c"] == nil {
		t.Error("pool-c should have been added")
	}
}

func TestRouter_FallbackToServiceDNS(t *testing.T) {
	logger := testLogger()
	r := NewRouter("default", logger)

	pools := []pool.PoolSpec{
		{Name: "sdxl", Workflows: []string{"txt2img"}},
	}
	r.Update(pools, nil)

	// No pods in registry, so should fall back to service DNS.
	client, err := r.ClientForWorkflow(context.Background(), "txt2img")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantURL := "http://cfy-sdxl.default.svc.cluster.local:8188"
	if client.PoolURL() != wantURL {
		t.Errorf("PoolURL() = %q, want %q (fallback to service DNS)", client.PoolURL(), wantURL)
	}
}

func TestPodRegistry_PollQueueDepths_UnreachablePods(t *testing.T) {
	pr := NewPodRegistry("test-pool", "test.svc", testLogger())
	now := time.Now()

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true, LastPoll: now, QueueSize: 2}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: true, LastPoll: now, QueueSize: 0}
	pr.mu.Unlock()

	// Verify the initial state is as expected.
	best := pr.BestPod()
	if best != "10.0.0.2" {
		t.Errorf("BestPod() = %q, want 10.0.0.2", best)
	}

	// Call PollQueueDepths with unreachable IPs -- pods should be marked unhealthy.
	pr.PollQueueDepths(context.Background(), &http.Client{Timeout: 1 * time.Second})

	pr.mu.RLock()
	p1 := pr.pods["10.0.0.1"]
	p2 := pr.pods["10.0.0.2"]
	pr.mu.RUnlock()

	if p1.Healthy {
		t.Error("pod 10.0.0.1 should be marked unhealthy after failed poll")
	}
	if p2.Healthy {
		t.Error("pod 10.0.0.2 should be marked unhealthy after failed poll")
	}

	// BestPod should now return "" since all pods are unhealthy.
	best = pr.BestPod()
	if best != "" {
		t.Errorf("BestPod() = %q, want empty string when all pods unhealthy", best)
	}
}

func TestPodRegistry_PollQueueDepths_ReachablePod(t *testing.T) {
	// Create a test server mimicking ComfyUI /queue with 1 running + 2 pending.
	mux := http.NewServeMux()
	mux.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"queue_running": []json.RawMessage{json.RawMessage(`[1,"id1",{},[],{}]`)},
			"queue_pending": []json.RawMessage{json.RawMessage(`[2,"id2",{},[],{}]`), json.RawMessage(`[3,"id3",{},[],{}]`)},
		}
		json.NewEncoder(w).Encode(resp)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	// PollQueueDepths builds URLs as "http://{ip}:8188". To redirect to our
	// test server, we use a custom transport that rewrites all :8188 dials to
	// the test server's actual address.
	serverAddr := server.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	customTransport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			if port == "8188" {
				return dialer.DialContext(ctx, network, serverAddr)
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	httpClient := &http.Client{Transport: customTransport, Timeout: 5 * time.Second}

	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true}
	pr.mu.Unlock()

	pr.PollQueueDepths(context.Background(), httpClient)

	pr.mu.RLock()
	p := pr.pods["10.0.0.1"]
	pr.mu.RUnlock()

	if !p.Healthy {
		t.Error("pod should be healthy after successful poll")
	}
	if p.QueueSize != 3 {
		t.Errorf("QueueSize = %d, want 3 (1 running + 2 pending)", p.QueueSize)
	}
	if p.LastPoll.IsZero() {
		t.Error("LastPoll should be set after successful poll")
	}
}

func TestPodRegistry_PollQueueDepths_MixedHealthy(t *testing.T) {
	// One server returns queue data, the other is unreachable.
	mux := http.NewServeMux()
	mux.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"queue_running": []json.RawMessage{},
			"queue_pending": []json.RawMessage{json.RawMessage(`[1,"id1",{},[],{}]`)},
		}
		json.NewEncoder(w).Encode(resp)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	serverAddr := server.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 1 * time.Second}
	customTransport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, _ := net.SplitHostPort(addr)
			// Only redirect 10.0.0.1:8188 to the real server; 10.0.0.2:8188 goes nowhere.
			if port == "8188" && host == "10.0.0.1" {
				return dialer.DialContext(ctx, network, serverAddr)
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	httpClient := &http.Client{Transport: customTransport, Timeout: 2 * time.Second}

	pr := NewPodRegistry("test-pool", "test.svc", testLogger())

	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: true}
	pr.mu.Unlock()

	pr.PollQueueDepths(context.Background(), httpClient)

	pr.mu.RLock()
	p1 := pr.pods["10.0.0.1"]
	p2 := pr.pods["10.0.0.2"]
	pr.mu.RUnlock()

	// Pod1 should be healthy with queue size 1.
	if !p1.Healthy {
		t.Error("pod 10.0.0.1 should be healthy")
	}
	if p1.QueueSize != 1 {
		t.Errorf("pod 10.0.0.1 QueueSize = %d, want 1", p1.QueueSize)
	}

	// Pod2 should be unhealthy (unreachable).
	if p2.Healthy {
		t.Error("pod 10.0.0.2 should be unhealthy (unreachable)")
	}

	// BestPod should return 10.0.0.1 (only healthy pod).
	best := pr.BestPod()
	if best != "10.0.0.1" {
		t.Errorf("BestPod() = %q, want 10.0.0.1", best)
	}
}

// ---------------------------------------------------------------------------
// BestPodAndDebit tests
// ---------------------------------------------------------------------------

func TestBestPodAndDebit_IncrementsQueue(t *testing.T) {
	pr := NewPodRegistry("test", "test.svc", testLogger())
	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true, QueueSize: 0, LastPoll: time.Now()}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: true, QueueSize: 0, LastPoll: time.Now()}
	pr.mu.Unlock()

	// First call should pick 10.0.0.1 (lex tie-break on equal queues)
	// and increment its QueueSize to 1.
	ip1 := pr.BestPodAndDebit()
	if ip1 != "10.0.0.1" {
		t.Fatalf("first call: got %q, want 10.0.0.1", ip1)
	}

	// Second call should now pick 10.0.0.2 (queue 0 < queue 1).
	ip2 := pr.BestPodAndDebit()
	if ip2 != "10.0.0.2" {
		t.Errorf("second call: got %q, want 10.0.0.2 (lower queue after debit)", ip2)
	}

	// Third call: both at queue 1, lex tie-break picks 10.0.0.1 again.
	ip3 := pr.BestPodAndDebit()
	if ip3 != "10.0.0.1" {
		t.Errorf("third call: got %q, want 10.0.0.1 (lex tie-break)", ip3)
	}
}

func TestBestPodAndDebit_SkipsWarmingPods(t *testing.T) {
	pr := NewPodRegistry("test", "test.svc", testLogger())
	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true, Warming: true, QueueSize: 0, LastPoll: time.Now()}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: true, QueueSize: 5, LastPoll: time.Now()}
	pr.mu.Unlock()

	ip := pr.BestPodAndDebit()
	if ip != "10.0.0.2" {
		t.Errorf("got %q, want 10.0.0.2 (warming pod should be skipped)", ip)
	}
}

// ---------------------------------------------------------------------------
// Draining state and HandleEndpointEvent tests
// ---------------------------------------------------------------------------

func TestBestPodAndDebit_SkipsDrainingPods(t *testing.T) {
	pr := NewPodRegistry("test", "test.svc", testLogger())
	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true, Draining: true, QueueSize: 0, LastPoll: time.Now()}
	pr.pods["10.0.0.2"] = &PodState{IP: "10.0.0.2", Healthy: true, QueueSize: 5, LastPoll: time.Now()}
	pr.mu.Unlock()

	ip := pr.BestPodAndDebit()
	if ip != "10.0.0.2" {
		t.Errorf("got %q, want 10.0.0.2 (draining pod should be skipped)", ip)
	}
}

func TestHandleEndpointEvent_MarksDraining(t *testing.T) {
	pr := NewPodRegistry("test", "test.svc", testLogger())
	pr.mu.Lock()
	pr.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true}
	pr.mu.Unlock()

	pr.HandleEndpointEvent("10.0.0.1", false, true)

	pr.mu.RLock()
	pod := pr.pods["10.0.0.1"]
	pr.mu.RUnlock()

	if !pod.Draining {
		t.Error("expected pod to be marked as Draining after terminating event")
	}
}

func TestHandleEndpointEvent_AddsNewServingPod(t *testing.T) {
	pr := NewPodRegistry("test", "test.svc", testLogger())

	// No warmup function — pod should be added as non-warming.
	pr.HandleEndpointEvent("10.0.0.5", true, false)

	pr.mu.RLock()
	pod, exists := pr.pods["10.0.0.5"]
	pr.mu.RUnlock()

	if !exists {
		t.Fatal("expected new pod to be added")
	}
	if !pod.Healthy {
		t.Error("expected new pod to be healthy")
	}
	if pod.Warming {
		t.Error("expected new pod to not be warming (no warmup func)")
	}
}

func TestHandleEndpointEvent_IgnoresUnknownTerminating(t *testing.T) {
	pr := NewPodRegistry("test", "test.svc", testLogger())

	// Terminating event for a pod we don't know about — should be a no-op.
	pr.HandleEndpointEvent("10.0.0.99", false, true)

	pr.mu.RLock()
	_, exists := pr.pods["10.0.0.99"]
	pr.mu.RUnlock()

	if exists {
		t.Error("should not add a pod from a terminating-only event")
	}
}

func TestRouter_HandlePodEvent(t *testing.T) {
	r := NewRouter("default", testLogger())
	pools := []pool.PoolSpec{
		{Name: "test-pool", Workflows: []string{"wf1"}},
	}
	r.Update(pools, map[string]*fingerprint.WorkflowManifest{})

	// Add a pod via the registry directly so we can test draining.
	r.mu.RLock()
	entry := r.poolEntries["test-pool"]
	r.mu.RUnlock()
	entry.registry.mu.Lock()
	entry.registry.pods["10.0.0.1"] = &PodState{IP: "10.0.0.1", Healthy: true}
	entry.registry.mu.Unlock()

	// Send a terminating event.
	r.HandlePodEvent(PodEvent{PoolName: "test-pool", IP: "10.0.0.1", Terminating: true})

	entry.registry.mu.RLock()
	pod := entry.registry.pods["10.0.0.1"]
	entry.registry.mu.RUnlock()

	if !pod.Draining {
		t.Error("expected pod to be draining after HandlePodEvent with terminating=true")
	}
}

func TestRouter_HandlePodEvent_UnknownPool(t *testing.T) {
	r := NewRouter("default", testLogger())
	// Should not panic on unknown pool.
	r.HandlePodEvent(PodEvent{PoolName: "nonexistent", IP: "10.0.0.1", Terminating: true})
}

// ---------------------------------------------------------------------------
// New test: Router.Start with background polling
// ---------------------------------------------------------------------------

func TestRouter_Start_BackgroundPolling(t *testing.T) {
	logger := testLogger()
	r := NewRouter("default", logger)
	r.SetPollInterval(50 * time.Millisecond) // fast poll for testing

	resolver := &mockResolver{
		ips: map[string][]string{
			"cfy-sdxl.default.svc.cluster.local": {"10.0.0.1", "10.0.0.2"},
		},
	}
	r.SetResolver(resolver)

	pools := []pool.PoolSpec{
		{Name: "sdxl", Workflows: []string{"txt2img"}},
	}
	r.Update(pools, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		r.Start(ctx)
		close(done)
	}()

	// Wait for at least one poll cycle.
	time.Sleep(200 * time.Millisecond)

	// Verify pods were discovered.
	registries := r.PoolRegistries()
	registry := registries["sdxl"]
	if registry == nil {
		t.Fatal("expected registry for pool sdxl")
	}

	pods := registry.Pods()
	if len(pods) != 2 {
		t.Errorf("expected 2 pods after background polling, got %d", len(pods))
	}

	cancel()
	<-done
}

// ---------------------------------------------------------------------------
// UpdateFromDNS error-path coverage.
//
// Regression coverage for the "dispatcher polls stale pod IPs" bug where a
// headless Service with zero endpoints (NXDOMAIN from CoreDNS) left the pod
// registry populated with dead IPs until the Service came back, causing
// minutes of wasted "no route to host" polls. See tcluster design doc 015 Phase D
// notes and the backlog entry "Dispatcher polls stale pod IPs after pod
// recreation" for the full incident writeup.
// ---------------------------------------------------------------------------

// errResolver is a DNSResolver that always returns a fixed error. It lets us
// drive UpdateFromDNS through the NXDOMAIN vs. transient error branches
// without standing up a real DNS server.
type errResolver struct {
	err error
}

func (e *errResolver) ResolveIPs(_ context.Context, _ string) ([]string, error) {
	return nil, e.err
}

// seedPods inserts fake pod entries directly into the registry so that
// UpdateFromDNS has something to remove. Avoids coupling the test to the
// "discover via successful DNS first" path.
func seedPods(pr *PodRegistry, ips ...string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for _, ip := range ips {
		pr.pods[ip] = &PodState{IP: ip, Healthy: true}
	}
}

func TestUpdateFromDNS_NXDOMAINClearsPods(t *testing.T) {
	pr := NewPodRegistry("qwen-image-2512-fp8-e4m3fn",
		"cfy-qwen-image-2512-fp8-e4m3fn.comfyui.svc.cluster.local",
		testLogger())

	// Simulate the state the dispatcher gets into right before a pool pod
	// is deleted: one healthy pod in the registry, reachable via its cached
	// IP.
	seedPods(pr, "10.0.170.106")
	if len(pr.Pods()) != 1 {
		t.Fatalf("seed failed: got %d pods, want 1", len(pr.Pods()))
	}

	// CoreDNS returns NXDOMAIN once the Service has zero endpoints. The
	// Go stdlib wraps this in *net.DNSError{IsNotFound: true}; the router's
	// Resolver further wraps it in an fmt.Errorf("resolving %q: %w", ...)
	// so the handler must unwrap with errors.As. We replicate the full
	// wrapping here to lock the behavior in place.
	nxdomain := &net.DNSError{
		Err:        "no such host",
		Name:       "cfy-qwen-image-2512-fp8-e4m3fn.comfyui.svc.cluster.local",
		IsNotFound: true,
	}
	wrapped := fmt.Errorf("resolving %q: %w",
		"cfy-qwen-image-2512-fp8-e4m3fn.comfyui.svc.cluster.local",
		nxdomain)

	pr.UpdateFromDNS(context.Background(), &errResolver{err: wrapped})

	if got := len(pr.Pods()); got != 0 {
		t.Errorf("after NXDOMAIN, registry should be empty, got %d pod(s): %+v",
			got, pr.Pods())
	}
}

func TestUpdateFromDNS_TransientErrorKeepsPods(t *testing.T) {
	pr := NewPodRegistry("qwen-image-edit-2511-bf16",
		"cfy-qwen-image-edit-2511-bf16.comfyui.svc.cluster.local",
		testLogger())

	seedPods(pr, "10.0.240.175", "10.0.240.176")
	if len(pr.Pods()) != 2 {
		t.Fatalf("seed failed: got %d pods, want 2", len(pr.Pods()))
	}

	// A transient DNS outage (DNS server unreachable, dial timeout, etc.)
	// is not a *net.DNSError with IsNotFound, so isNXDOMAIN returns false
	// and UpdateFromDNS must keep the existing pod set so routing still
	// works through the last-known good IPs while DNS recovers.
	transient := errors.New("dial udp 172.20.0.10:53: connection refused")

	pr.UpdateFromDNS(context.Background(), &errResolver{err: transient})

	if got := len(pr.Pods()); got != 2 {
		t.Errorf("after transient DNS error, registry should still have 2 pods, got %d",
			got)
	}
}

func TestIsNXDOMAIN(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil",
			err:  nil,
			want: false,
		},
		{
			name: "plain error",
			err:  errors.New("boom"),
			want: false,
		},
		{
			name: "DNSError IsNotFound=true",
			err:  &net.DNSError{Err: "no such host", IsNotFound: true},
			want: true,
		},
		{
			name: "DNSError IsNotFound=false (e.g. timeout)",
			err:  &net.DNSError{Err: "i/o timeout", IsTimeout: true},
			want: false,
		},
		{
			name: "wrapped NXDOMAIN",
			err: fmt.Errorf("resolving %q: %w", "foo",
				&net.DNSError{Err: "no such host", IsNotFound: true}),
			want: true,
		},
		{
			name: "wrapped non-NXDOMAIN DNS error",
			err: fmt.Errorf("resolving %q: %w", "foo",
				&net.DNSError{Err: "i/o timeout", IsTimeout: true}),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNXDOMAIN(tc.err); got != tc.want {
				t.Errorf("isNXDOMAIN(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
