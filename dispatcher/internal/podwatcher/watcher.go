// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package podwatcher provides push-based pod lifecycle awareness via
// Kubernetes EndpointSlice informers. It supplements the router's DNS
// polling with sub-second detection of pod termination (spot preemption,
// scale-down, rolling updates) and new pod readiness.
package podwatcher

import (
	"context"
	"log/slog"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/k8s"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

const (
	// serviceNameLabel is the standard K8s label on EndpointSlices that
	// identifies the owning Service.
	serviceNameLabel = "kubernetes.io/service-name"

	// poolServicePrefix is the naming convention for dispatcher-managed
	// headless Services (see k8s.ServiceName / k8s.ResourcePrefix).
	poolServicePrefix = k8s.ResourcePrefix
)

// Event describes a lifecycle change for a single pod IP in a pool.
type Event struct {
	PoolName    string
	IP          string
	Serving     bool
	Terminating bool
}

// EventHandler is called for each pod lifecycle event extracted from
// an EndpointSlice change.
type EventHandler func(event Event)

// Watcher watches EndpointSlice resources in a namespace and emits
// pod lifecycle events to the registered handler.
type Watcher struct {
	factory informers.SharedInformerFactory
	handler EventHandler
	logger  *slog.Logger
}

// New creates a Watcher that watches EndpointSlices in the given namespace.
// The handler is called for each pod IP event extracted from EndpointSlice
// changes. Only EndpointSlices belonging to dispatcher-managed Services
// (prefixed with k8s.ResourcePrefix, currently "cfy-") are processed.
func New(clientset kubernetes.Interface, namespace string, handler EventHandler, logger *slog.Logger) *Watcher {
	factory := informers.NewSharedInformerFactoryWithOptions(
		clientset,
		0, // no resync — we rely on watch events
		informers.WithNamespace(namespace),
	)

	w := &Watcher{
		factory: factory,
		handler: handler,
		logger:  logger,
	}

	esInformer := factory.Discovery().V1().EndpointSlices().Informer()
	esInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if es, ok := obj.(*discoveryv1.EndpointSlice); ok {
				w.processEndpointSlice(es)
			}
		},
		UpdateFunc: func(_, newObj interface{}) {
			if es, ok := newObj.(*discoveryv1.EndpointSlice); ok {
				w.processEndpointSlice(es)
			}
		},
		// Delete: pods will be cleaned up by the DNS polling fallback.
		// We don't need to handle EndpointSlice deletion explicitly
		// because a deleted EndpointSlice means the Service is gone
		// (pool was removed), which the reconciler handles.
	})

	return w
}

// Start begins watching EndpointSlices. Blocks until ctx is cancelled.
func (w *Watcher) Start(ctx context.Context) {
	w.logger.Info("starting EndpointSlice watcher")
	w.factory.Start(ctx.Done())
	w.factory.WaitForCacheSync(ctx.Done())
	w.logger.Info("EndpointSlice watcher cache synced")
	<-ctx.Done()
}

// processEndpointSlice extracts pod lifecycle events from an EndpointSlice
// and dispatches them to the handler.
func (w *Watcher) processEndpointSlice(es *discoveryv1.EndpointSlice) {
	// Only process EndpointSlices for dispatcher-managed Services.
	serviceName := es.Labels[serviceNameLabel]
	if !strings.HasPrefix(serviceName, poolServicePrefix) {
		return
	}
	poolName := strings.TrimPrefix(serviceName, poolServicePrefix)

	for _, ep := range es.Endpoints {
		if len(ep.Addresses) == 0 {
			continue
		}
		ip := ep.Addresses[0]

		serving := ep.Conditions.Serving != nil && *ep.Conditions.Serving
		terminating := ep.Conditions.Terminating != nil && *ep.Conditions.Terminating

		w.handler(Event{
			PoolName:    poolName,
			IP:          ip,
			Serving:     serving,
			Terminating: terminating,
		})
	}
}
