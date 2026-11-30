// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
)

var (
	// RequestsTotal counts the total number of requests by pool, workflow, method, and HTTP status code.
	RequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_requests_total",
			Help: "Total number of requests by pool, workflow, method, and HTTP status code.",
		},
		[]string{"pool", "workflow", "method", "status"},
	)

	// RequestDuration tracks request duration in seconds by pool and workflow.
	RequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "dispatcher_request_duration_seconds",
			Help:    "Request duration in seconds by pool and workflow.",
			Buckets: []float64{1, 2.5, 5, 10, 15, 30, 60, 120, 300},
		},
		[]string{"pool", "workflow"},
	)

	// WarmupTotal counts warmup attempts by pool and outcome.
	WarmupTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_warmup_total",
			Help: "Total warmup attempts by pool and outcome (success or failure).",
		},
		[]string{"pool", "outcome"},
	)

	// PoolInfo is a gauge (always 1) that exposes pool metadata as labels.
	// The gpu_tier label was removed per tcluster design doc 015 — tier was a
	// premature commitment that baked architecture names into the
	// dispatcher. Replaced with vram_source (the peak_vram_mib provenance
	// marker) for the same observability goal with strictly lower
	// cardinality. The numeric peak is exposed separately via
	// PoolDeclaredPeakVRAMMib.
	PoolInfo = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "dispatcher_pool_info",
			Help: "Pool metadata gauge (value always 1). Labels describe the pool.",
		},
		[]string{"pool", "vram_source", "policy", "pool_class"},
	)

	// PoolDeclaredPeakVRAMMib exposes the declared peak VRAM per pool in
	// MiB. Used by Grafana alerts for drift detection against DCGM's
	// DCGM_FI_DEV_FB_USED (see tcluster design doc 015 Decision 1 and the RESOLVED
	// drift-detection question).
	PoolDeclaredPeakVRAMMib = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "dispatcher_pool_declared_peak_vram_mib",
			Help: "Operator-declared peak VRAM requirement (MiB) per dispatcher-managed pool.",
		},
		[]string{"pool"},
	)

	// WorkflowMissingVRAMAnnotationTotal counts workflows that were
	// presented to the dispatcher without a resources.peak_vram_mib
	// annotation. Emitted on every load, so the counter can be used to
	// alert on "unannotated workflow shipped". See TC-015-10.
	WorkflowMissingVRAMAnnotationTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_workflow_missing_vram_annotation_total",
			Help: "Workflows encountered with no resources.peak_vram_mib annotation.",
		},
		[]string{"workflow"},
	)

	// PoolQueueDepth tracks the current queue depth (running + pending) per pod.
	PoolQueueDepth = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "dispatcher_pool_queue_depth",
			Help: "Current queue depth (running + pending) per pod.",
		},
		[]string{"pool", "pod"},
	)

	// PoolPodsTotal tracks the number of pods per pool by health state.
	PoolPodsTotal = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "dispatcher_pool_pods_total",
			Help: "Number of pods per pool by health state.",
		},
		[]string{"pool", "state"},
	)

	// BackendErrors counts errors communicating with ComfyUI backend pods.
	BackendErrors = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_backend_errors_total",
			Help: "Errors communicating with ComfyUI backend pods.",
		},
		[]string{"pool", "stage"},
	)

	// RedisConnected indicates whether the dispatcher has a healthy Redis
	// connection (1=connected, 0=disconnected). Phase 1 ship gate.
	RedisConnected = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "dispatcher_redis_connected",
			Help: "Whether the dispatcher has an active Redis connection (1=connected, 0=disconnected).",
		},
	)

	// --- Job API metrics (design doc 010) ---

	// JobsTotal counts jobs by workflow and terminal outcome.
	JobsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_jobs_total",
			Help: "Total jobs by workflow and outcome.",
		},
		[]string{"workflow", "outcome"},
	)

	// JobsActive tracks currently in-flight (non-terminal) jobs by workflow.
	JobsActive = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "dispatcher_jobs_active",
			Help: "Currently in-flight jobs by workflow.",
		},
		[]string{"workflow"},
	)

	// JobDurationSeconds observes job duration by workflow and outcome.
	JobDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "dispatcher_job_duration_seconds",
			Help:    "Job duration by workflow and outcome.",
			Buckets: []float64{1, 2.5, 5, 10, 15, 30, 60, 120, 300},
		},
		[]string{"workflow", "outcome"},
	)

	// S3OperationsTotal counts S3 put/get operations for job artifacts.
	S3OperationsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_s3_operations_total",
			Help: "S3 operations for job artifacts by direction and outcome.",
		},
		[]string{"direction", "outcome"},
	)

	// RedisOperationsTotal counts Redis commands by operation and outcome.
	RedisOperationsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_redis_operations_total",
			Help: "Redis operations by command and outcome.",
		},
		[]string{"op", "outcome"},
	)

	// ReaperRunsTotal counts reaper loop iterations by outcome.
	ReaperRunsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dispatcher_reaper_runs_total",
			Help: "Reaper loop iterations by outcome.",
		},
		[]string{"outcome"},
	)

	// ReaperJobsTimedOutTotal counts jobs force-failed by the reaper.
	ReaperJobsTimedOutTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "dispatcher_reaper_jobs_timed_out_total",
			Help: "Jobs force-failed by the reaper due to deadline expiry.",
		},
	)
)

// PodSnapshot is a lightweight view of pod state used to decouple metrics
// from the router package and avoid circular dependencies.
type PodSnapshot struct {
	IP        string
	QueueSize int
	Healthy   bool
}

// UpdatePodMetrics publishes per-pod queue depth gauges and per-pool pod counts.
func UpdatePodMetrics(pool string, pods []PodSnapshot) {
	healthy, unhealthy := 0, 0
	for _, pod := range pods {
		PoolQueueDepth.WithLabelValues(pool, pod.IP).Set(float64(pod.QueueSize))
		if pod.Healthy {
			healthy++
		} else {
			unhealthy++
		}
	}
	PoolPodsTotal.WithLabelValues(pool, "healthy").Set(float64(healthy))
	PoolPodsTotal.WithLabelValues(pool, "unhealthy").Set(float64(unhealthy))
}

// DeletePodMetrics removes the queue depth gauge for a pod that is no longer tracked.
func DeletePodMetrics(pool, ip string) {
	PoolQueueDepth.DeleteLabelValues(pool, ip)
}

// UpdatePoolInfo resets and re-publishes the pool info gauge from current pool specs.
// Also resets and re-publishes the declared peak VRAM gauge.
func UpdatePoolInfo(pools []pool.PoolSpec, policy string) {
	PoolInfo.Reset()
	PoolDeclaredPeakVRAMMib.Reset()
	for _, p := range pools {
		PoolInfo.WithLabelValues(p.Name, p.VRAMSource, policy, p.PoolClass).Set(1)
		PoolDeclaredPeakVRAMMib.WithLabelValues(p.Name).Set(float64(p.PeakVRAMMib))
	}
}
