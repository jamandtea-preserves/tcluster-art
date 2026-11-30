// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package podwatcher

import (
	"context"
	"sync"
	"testing"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"log/slog"
	"os"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func boolPtr(b bool) *bool { return &b }

func TestWatcher_ProcessesEndpointSlice(t *testing.T) {
	clientset := fake.NewSimpleClientset()

	var mu sync.Mutex
	var events []Event

	w := New(clientset, "comfyui", func(e Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}, testLogger())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go w.Start(ctx)
	// Wait for cache sync.
	time.Sleep(100 * time.Millisecond)

	// Create an EndpointSlice for a dispatcher-managed Service.
	es := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cfy-qwen-fp8-critical-abc",
			Namespace: "comfyui",
			Labels: map[string]string{
				"kubernetes.io/service-name": "cfy-qwen-fp8-critical",
			},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses: []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{
					Serving:     boolPtr(true),
					Terminating: boolPtr(false),
				},
			},
			{
				Addresses: []string{"10.0.0.2"},
				Conditions: discoveryv1.EndpointConditions{
					Serving:     boolPtr(false),
					Terminating: boolPtr(true),
				},
			},
		},
	}

	_, err := clientset.DiscoveryV1().EndpointSlices("comfyui").Create(ctx, es, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create EndpointSlice: %v", err)
	}

	// Wait for informer to process.
	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(events), events)
	}

	// Check first event (serving pod).
	found := false
	for _, e := range events {
		if e.IP == "10.0.0.1" {
			found = true
			if e.PoolName != "qwen-fp8-critical" {
				t.Errorf("event pool = %q, want %q", e.PoolName, "qwen-fp8-critical")
			}
			if !e.Serving {
				t.Error("expected serving=true for 10.0.0.1")
			}
			if e.Terminating {
				t.Error("expected terminating=false for 10.0.0.1")
			}
		}
	}
	if !found {
		t.Error("no event for 10.0.0.1")
	}

	// Check second event (terminating pod).
	found = false
	for _, e := range events {
		if e.IP == "10.0.0.2" {
			found = true
			if !e.Terminating {
				t.Error("expected terminating=true for 10.0.0.2")
			}
			if e.Serving {
				t.Error("expected serving=false for 10.0.0.2")
			}
		}
	}
	if !found {
		t.Error("no event for 10.0.0.2")
	}
}

func TestWatcher_IgnoresNonDispatcherServices(t *testing.T) {
	clientset := fake.NewSimpleClientset()

	var mu sync.Mutex
	var events []Event

	w := New(clientset, "comfyui", func(e Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}, testLogger())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go w.Start(ctx)
	time.Sleep(100 * time.Millisecond)

	// Create an EndpointSlice for a non-dispatcher Service.
	es := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "some-other-service-abc",
			Namespace: "comfyui",
			Labels: map[string]string{
				"kubernetes.io/service-name": "some-other-service",
			},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses: []string{"10.0.0.5"},
				Conditions: discoveryv1.EndpointConditions{
					Serving: boolPtr(true),
				},
			},
		},
	}

	_, err := clientset.DiscoveryV1().EndpointSlices("comfyui").Create(ctx, es, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create EndpointSlice: %v", err)
	}

	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	if len(events) != 0 {
		t.Errorf("expected 0 events for non-dispatcher service, got %d", len(events))
	}
}
