// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/metrics"
)

// stalePollThreshold is the maximum age of a poll result before it is
// considered stale and excluded from queue-depth-based selection.
const stalePollThreshold = 30 * time.Second

// perPodPollTimeout is the timeout for each individual pod queue query.
const perPodPollTimeout = 5 * time.Second

// PodState holds the observed state of a single ComfyUI pod.
type PodState struct {
	IP        string
	QueueSize int // running + pending from /queue
	Healthy   bool
	Warming   bool // true while warmup prompt is in-flight
	Draining  bool // true when EndpointSlice reports terminating
	LastPoll  time.Time
}

// WarmupFunc submits a warmup prompt to a pod and blocks until done.
// The pod IP is provided; the function should submit a workflow and wait
// for it to complete (triggering model loading). Returns an error if
// submission or completion polling fails.
type WarmupFunc func(ctx context.Context, podIP string) error

// PodRegistry tracks pods belonging to a single pool and selects the
// least-loaded healthy pod for routing.
type PodRegistry struct {
	mu          sync.RWMutex
	poolName    string
	serviceHost string // headless Service hostname (without port)
	pods        map[string]*PodState
	roundRobin  atomic.Uint64
	logger      *slog.Logger
	warmupFn    WarmupFunc // called in a goroutine when a new pod is discovered
}

// NewPodRegistry creates a registry for the given pool and headless service hostname.
func NewPodRegistry(poolName, serviceHost string, logger *slog.Logger) *PodRegistry {
	return &PodRegistry{
		poolName:    poolName,
		serviceHost: serviceHost,
		pods:        make(map[string]*PodState),
		logger:      logger,
	}
}

// SetWarmupFunc sets the function called to warm up newly discovered pods.
func (pr *PodRegistry) SetWarmupFunc(fn WarmupFunc) {
	pr.warmupFn = fn
}

// UpdateFromDNS resolves the headless Service and syncs the pod list.
// New IPs are added as healthy with QueueSize=0. IPs no longer in DNS are removed.
//
// DNS error handling is deliberately two-tiered:
//
//  1. NXDOMAIN (no such host) — CoreDNS / kube-dns returns this when a
//     headless Service has *zero* endpoints (i.e., every backing pod is
//     terminating or has been deleted). This is NOT a resolver outage; it
//     is ground truth that the Service currently has no ready pods. We
//     proceed with an empty IP slice, which naturally drains the pod
//     registry via the existing remove-missing-pods loop. This is what
//     makes cordon-and-relocate and out-of-band scale-downs converge
//     cleanly instead of the registry keeping a dead pod IP forever.
//
//  2. Any other error (DNS server unreachable, context deadline, etc.) is
//     treated as transient: we retain the existing pods so that routing
//     still works through the last-known good set until the resolver
//     recovers.
func (pr *PodRegistry) UpdateFromDNS(ctx context.Context, resolver DNSResolver) {
	ips, err := resolver.ResolveIPs(ctx, pr.serviceHost)
	if err != nil {
		if isNXDOMAIN(err) {
			pr.logger.Info("service has no endpoints, clearing pod registry",
				slog.String("pool", pr.poolName),
				slog.String("host", pr.serviceHost),
			)
			// Fall through with an empty ips slice — the drain loop
			// below will remove every stale pod from the registry.
			ips = nil
		} else {
			pr.logger.Warn("DNS resolution failed for pool, keeping existing pods",
				slog.String("pool", pr.poolName),
				slog.String("host", pr.serviceHost),
				slog.String("error", err.Error()),
			)
			return
		}
	}

	ipSet := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		ipSet[ip] = struct{}{}
	}

	pr.mu.Lock()
	defer pr.mu.Unlock()

	// Remove pods no longer in DNS.
	for ip := range pr.pods {
		if _, ok := ipSet[ip]; !ok {
			pr.logger.Info("removing pod no longer in DNS",
				slog.String("pool", pr.poolName),
				slog.String("ip", ip),
			)
			delete(pr.pods, ip)
			metrics.DeletePodMetrics(pr.poolName, ip)
		}
	}

	// Add new pods. New pods start in Warming state if a warmup function
	// is configured — they won't receive real traffic until warmup completes.
	for _, ip := range ips {
		if _, exists := pr.pods[ip]; !exists {
			warming := pr.warmupFn != nil
			pr.logger.Info("discovered new pod via DNS",
				slog.String("pool", pr.poolName),
				slog.String("ip", ip),
				slog.Bool("warming", warming),
			)
			pr.pods[ip] = &PodState{
				IP:      ip,
				Healthy: true,
				Warming: warming,
			}
			if warming {
				go pr.runWarmup(ip)
			}
		}
	}
}

// runWarmup submits a warmup prompt to a new pod and clears the Warming
// flag on completion. The flag is cleared on both success and failure —
// a cold pod is better than a permanently stuck one. The outcome is
// logged distinctly and emitted as a metric.
func (pr *PodRegistry) runWarmup(podIP string) {
	pr.logger.Info("starting warmup for pod",
		slog.String("pool", pr.poolName),
		slog.String("ip", podIP),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	err := pr.warmupFn(ctx, podIP)

	pr.mu.Lock()
	if pod, ok := pr.pods[podIP]; ok {
		pod.Warming = false
		if err != nil {
			pr.logger.Warn("warmup failed for pod",
				slog.String("pool", pr.poolName),
				slog.String("ip", podIP),
				slog.String("error", err.Error()),
			)
			metrics.WarmupTotal.WithLabelValues(pr.poolName, "failure").Inc()
		} else {
			pr.logger.Info("warmup succeeded for pod",
				slog.String("pool", pr.poolName),
				slog.String("ip", podIP),
			)
			metrics.WarmupTotal.WithLabelValues(pr.poolName, "success").Inc()
		}
	}
	pr.mu.Unlock()
}

// PollQueueDepths queries each pod's ComfyUI /queue endpoint and updates state.
// Pods that fail to respond are marked unhealthy.
func (pr *PodRegistry) PollQueueDepths(ctx context.Context, httpClient *http.Client) {
	pr.mu.RLock()
	// Take a snapshot of IPs to poll.
	ips := make([]string, 0, len(pr.pods))
	for ip := range pr.pods {
		ips = append(ips, ip)
	}
	pr.mu.RUnlock()

	if len(ips) == 0 {
		return
	}

	type pollResult struct {
		ip      string
		running int
		pending int
		err     error
	}

	results := make(chan pollResult, len(ips))
	var wg sync.WaitGroup

	for _, ip := range ips {
		wg.Add(1)
		go func(podIP string) {
			defer wg.Done()
			podCtx, cancel := context.WithTimeout(ctx, perPodPollTimeout)
			defer cancel()

			podURL := fmt.Sprintf("http://%s:8188", podIP)
			client := comfyui.NewClientWithHTTP(podURL, httpClient)
			running, pending, err := client.GetQueue(podCtx)
			results <- pollResult{ip: podIP, running: running, pending: pending, err: err}
		}(ip)
	}

	// Close channel once all goroutines complete.
	go func() {
		wg.Wait()
		close(results)
	}()

	now := time.Now()

	pr.mu.Lock()
	defer pr.mu.Unlock()

	for r := range results {
		pod, exists := pr.pods[r.ip]
		if !exists {
			// Pod was removed by a concurrent UpdateFromDNS; skip.
			continue
		}
		if r.err != nil {
			pod.Healthy = false
			metrics.RecordBackendError(pr.poolName, "queue_poll")
			pr.logger.Warn("pod queue poll failed",
				slog.String("pool", pr.poolName),
				slog.String("ip", r.ip),
				slog.String("error", r.err.Error()),
			)
		} else {
			pod.QueueSize = r.running + r.pending
			pod.Healthy = true
			pod.LastPoll = now
			pr.logger.Debug("pod queue depth updated",
				slog.String("pool", pr.poolName),
				slog.String("ip", r.ip),
				slog.Int("running", r.running),
				slog.Int("pending", r.pending),
				slog.Int("queue_size", pod.QueueSize),
			)
		}
	}

	pr.publishMetrics()
}

// BestPod returns the IP of the least-loaded healthy pod.
//
// Selection: healthy pods with recent data (LastPoll < 30s ago) are sorted by
// QueueSize ascending, then by IP for deterministic tie-breaking.
// If no queue data is available, round-robin across healthy pods.
// Returns "" if no pods exist.
func (pr *PodRegistry) BestPod() string {
	pr.mu.RLock()
	defer pr.mu.RUnlock()

	if len(pr.pods) == 0 {
		return ""
	}

	now := time.Now()

	// Collect healthy pods with fresh queue data.
	type candidate struct {
		ip        string
		queueSize int
	}
	var fresh []candidate
	var healthy []string

	for _, pod := range pr.pods {
		if !pod.Healthy || pod.Warming || pod.Draining {
			continue
		}
		healthy = append(healthy, pod.IP)
		if !pod.LastPoll.IsZero() && now.Sub(pod.LastPoll) < stalePollThreshold {
			fresh = append(fresh, candidate{ip: pod.IP, queueSize: pod.QueueSize})
		}
	}

	// If we have fresh queue data, pick the least-loaded pod.
	if len(fresh) > 0 {
		sort.Slice(fresh, func(i, j int) bool {
			if fresh[i].queueSize != fresh[j].queueSize {
				return fresh[i].queueSize < fresh[j].queueSize
			}
			return fresh[i].ip < fresh[j].ip
		})
		return fresh[0].ip
	}

	// Fallback: round-robin across healthy pods.
	if len(healthy) > 0 {
		sort.Strings(healthy)
		idx := pr.roundRobin.Add(1) - 1
		return healthy[idx%uint64(len(healthy))]
	}

	return ""
}

// BestPodAndDebit selects the least-loaded healthy pod (same algorithm as
// BestPod) and atomically increments its QueueSize. This prevents the
// thundering-herd problem where concurrent callers all see the same
// "lowest queue" pod between poll intervals. The real queue depth from
// the next poll corrects any drift.
//
// NOTE: The optimistic debit is in-process only. If multiple dispatcher
// instances run concurrently, each maintains its own QueueSize map and
// the debit is invisible across instances — recreating the thundering
// herd at the inter-instance level. To support multi-dispatcher, the
// debit would need to be externalized (e.g., Redis atomic counter per
// pod, reset on poll) or replaced with push-based queue updates from
// ComfyUI. See tcluster design doc 015 §Queue Architecture for context.
func (pr *PodRegistry) BestPodAndDebit() string {
	pr.mu.Lock()
	defer pr.mu.Unlock()

	if len(pr.pods) == 0 {
		return ""
	}

	now := time.Now()

	type candidate struct {
		ip        string
		queueSize int
	}
	var fresh []candidate
	var healthy []string

	for _, pod := range pr.pods {
		if !pod.Healthy || pod.Warming || pod.Draining {
			continue
		}
		healthy = append(healthy, pod.IP)
		if !pod.LastPoll.IsZero() && now.Sub(pod.LastPoll) < stalePollThreshold {
			fresh = append(fresh, candidate{ip: pod.IP, queueSize: pod.QueueSize})
		}
	}

	var selected string

	if len(fresh) > 0 {
		sort.Slice(fresh, func(i, j int) bool {
			if fresh[i].queueSize != fresh[j].queueSize {
				return fresh[i].queueSize < fresh[j].queueSize
			}
			return fresh[i].ip < fresh[j].ip
		})
		selected = fresh[0].ip
	} else if len(healthy) > 0 {
		sort.Strings(healthy)
		idx := pr.roundRobin.Add(1) - 1
		selected = healthy[idx%uint64(len(healthy))]
	}

	if selected != "" {
		if pod, ok := pr.pods[selected]; ok {
			pod.QueueSize++
		}
	}

	return selected
}

// HandleEndpointEvent processes an EndpointSlice event for a single pod IP.
// This supplements DNS polling with push-based lifecycle detection from K8s.
//
//   - terminating=true: mark pod as Draining (stop routing, keep in registry)
//   - serving=true, pod unknown: add pod and trigger warmup
//   - pod absent from EndpointSlice: handled by DNS polling (not here)
func (pr *PodRegistry) HandleEndpointEvent(ip string, serving, terminating bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()

	pod, exists := pr.pods[ip]

	if terminating && exists {
		if !pod.Draining {
			pod.Draining = true
			pr.logger.Info("pod entering drain (EndpointSlice terminating)",
				slog.String("pool", pr.poolName),
				slog.String("ip", ip),
			)
		}
		return
	}

	if serving && !exists {
		warming := pr.warmupFn != nil
		pr.logger.Info("discovered new pod via EndpointSlice",
			slog.String("pool", pr.poolName),
			slog.String("ip", ip),
			slog.Bool("warming", warming),
		)
		pr.pods[ip] = &PodState{
			IP:      ip,
			Healthy: true,
			Warming: warming,
		}
		if warming {
			go pr.runWarmup(ip)
		}
	}
}

// publishMetrics converts current pod state to PodSnapshots and publishes metrics.
// Must be called with pr.mu held.
func (pr *PodRegistry) publishMetrics() {
	snapshots := make([]metrics.PodSnapshot, 0, len(pr.pods))
	for _, pod := range pr.pods {
		snapshots = append(snapshots, metrics.PodSnapshot{
			IP:        pod.IP,
			QueueSize: pod.QueueSize,
			Healthy:   pod.Healthy,
		})
	}
	metrics.UpdatePodMetrics(pr.poolName, snapshots)
}

// isNXDOMAIN reports whether err represents a DNS "name does not exist"
// response (NXDOMAIN). The Go stdlib surfaces this as *net.DNSError with
// IsNotFound == true, wrapped inside a more descriptive error from the
// resolver layer (e.g. "resolving \"foo\": lookup foo: no such host"),
// so errors.As is required to unwrap.
//
// For a headless Kubernetes Service this response is ground truth —
// "this Service currently has zero endpoints" — and should drain the
// pod registry, not be treated as a transient DNS failure.
func isNXDOMAIN(err error) bool {
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		return false
	}
	return dnsErr.IsNotFound
}

// Pods returns a snapshot of all pod states (for debugging/metrics).
func (pr *PodRegistry) Pods() []PodState {
	pr.mu.RLock()
	defer pr.mu.RUnlock()

	states := make([]PodState, 0, len(pr.pods))
	for _, pod := range pr.pods {
		states = append(states, *pod)
	}
	sort.Slice(states, func(i, j int) bool {
		return states[i].IP < states[j].IP
	})
	return states
}
