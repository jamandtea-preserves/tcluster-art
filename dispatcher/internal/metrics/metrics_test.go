// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
)

func TestUpdatePoolInfo(t *testing.T) {
	t.Run("publishes gauges for two pools", func(t *testing.T) {
		PoolInfo.Reset()
		PoolDeclaredPeakVRAMMib.Reset()

		pools := []pool.PoolSpec{
			{Name: "sdxl", PeakVRAMMib: 12000, VRAMSource: "measured-2026-04-12", PoolClass: "critical"},
			{Name: "flux", PeakVRAMMib: 47104, VRAMSource: "measured-2026-04-12", PoolClass: "critical"},
		}
		UpdatePoolInfo(pools, "optimized")

		val := testutil.ToFloat64(PoolInfo.WithLabelValues("sdxl", "measured-2026-04-12", "optimized", "critical"))
		if val != 1 {
			t.Errorf("PoolInfo(sdxl, measured, optimized, critical) = %f, want 1", val)
		}
		val = testutil.ToFloat64(PoolInfo.WithLabelValues("flux", "measured-2026-04-12", "optimized", "critical"))
		if val != 1 {
			t.Errorf("PoolInfo(flux, measured, optimized, critical) = %f, want 1", val)
		}

		count := testutil.CollectAndCount(PoolInfo)
		if count != 2 {
			t.Errorf("PoolInfo series count = %d, want 2", count)
		}

		// Verify peak VRAM gauge.
		if got := testutil.ToFloat64(PoolDeclaredPeakVRAMMib.WithLabelValues("sdxl")); got != 12000 {
			t.Errorf("PoolDeclaredPeakVRAMMib(sdxl) = %f, want 12000", got)
		}
		if got := testutil.ToFloat64(PoolDeclaredPeakVRAMMib.WithLabelValues("flux")); got != 47104 {
			t.Errorf("PoolDeclaredPeakVRAMMib(flux) = %f, want 47104", got)
		}
	})

	t.Run("reset clears old pools before publishing new ones", func(t *testing.T) {
		PoolInfo.Reset()
		PoolDeclaredPeakVRAMMib.Reset()

		oldPools := []pool.PoolSpec{
			{Name: "old-pool", PeakVRAMMib: 4000, VRAMSource: "estimate-pending-measurement", PoolClass: "critical"},
		}
		UpdatePoolInfo(oldPools, "single")

		val := testutil.ToFloat64(PoolInfo.WithLabelValues("old-pool", "estimate-pending-measurement", "single", "critical"))
		if val != 1 {
			t.Errorf("PoolInfo(old-pool) = %f, want 1", val)
		}

		newPools := []pool.PoolSpec{
			{Name: "new-a", PeakVRAMMib: 20000, VRAMSource: "measured-test", PoolClass: "critical"},
			{Name: "new-b", PeakVRAMMib: 47104, VRAMSource: "measured-test", PoolClass: "standard"},
		}
		UpdatePoolInfo(newPools, "optimized")

		val = testutil.ToFloat64(PoolInfo.WithLabelValues("new-a", "measured-test", "optimized", "critical"))
		if val != 1 {
			t.Errorf("PoolInfo(new-a) = %f, want 1", val)
		}
		val = testutil.ToFloat64(PoolInfo.WithLabelValues("new-b", "measured-test", "optimized", "standard"))
		if val != 1 {
			t.Errorf("PoolInfo(new-b) = %f, want 1", val)
		}

		count := testutil.CollectAndCount(PoolInfo)
		if count != 2 {
			t.Errorf("PoolInfo series count = %d, want 2", count)
		}

		// Verify old pool's peak VRAM series was cleared.
		if got := testutil.CollectAndCount(PoolDeclaredPeakVRAMMib); got != 2 {
			t.Errorf("PoolDeclaredPeakVRAMMib series count = %d, want 2", got)
		}
	})
}

func TestRequestsTotal(t *testing.T) {
	tests := []struct {
		name     string
		pool     string
		workflow string
		method   string
		status   int
		calls    int
		want     float64
	}{
		{
			name:     "single increment",
			pool:     "sdxl",
			workflow: "txt2img",
			method:   "POST",
			status:   200,
			calls:    1,
			want:     1,
		},
		{
			name:     "multiple increments",
			pool:     "flux",
			workflow: "img2img",
			method:   "POST",
			status:   500,
			calls:    3,
			want:     3,
		},
		{
			name:     "different status code",
			pool:     "sd3",
			workflow: "txt2img",
			method:   "GET",
			status:   404,
			calls:    2,
			want:     2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			RequestsTotal.Reset()

			for range tt.calls {
				RecordRequest(tt.pool, tt.workflow, tt.method, tt.status, 100*time.Millisecond)
			}

			counter, err := RequestsTotal.GetMetricWithLabelValues(tt.pool, tt.workflow, tt.method, strconv.Itoa(tt.status))
			if err != nil {
				t.Fatalf("GetMetricWithLabelValues: %v", err)
			}
			got := testutil.ToFloat64(counter)
			if got != tt.want {
				t.Errorf("RequestsTotal = %f, want %f", got, tt.want)
			}
		})
	}
}

func TestRequestDuration(t *testing.T) {
	tests := []struct {
		name      string
		pool      string
		workflow  string
		durations []time.Duration
		wantCount uint64
	}{
		{
			name:      "single observation",
			pool:      "sdxl",
			workflow:  "txt2img",
			durations: []time.Duration{150 * time.Millisecond},
			wantCount: 1,
		},
		{
			name:     "multiple observations",
			pool:     "flux",
			workflow: "img2img",
			durations: []time.Duration{
				100 * time.Millisecond,
				200 * time.Millisecond,
				300 * time.Millisecond,
			},
			wantCount: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			RequestDuration.Reset()

			for _, d := range tt.durations {
				RecordRequest(tt.pool, tt.workflow, "POST", 200, d)
			}

			observer, err := RequestDuration.GetMetricWithLabelValues(tt.pool, tt.workflow)
			if err != nil {
				t.Fatalf("GetMetricWithLabelValues: %v", err)
			}

			// Extract the histogram proto to inspect sample count.
			var m dto.Metric
			if err := observer.(prometheus.Metric).Write(&m); err != nil {
				t.Fatalf("Write metric: %v", err)
			}
			gotCount := m.GetHistogram().GetSampleCount()
			if gotCount != tt.wantCount {
				t.Errorf("RequestDuration sample count = %d, want %d", gotCount, tt.wantCount)
			}

			// Verify sum is positive (all durations are > 0).
			gotSum := m.GetHistogram().GetSampleSum()
			if gotSum <= 0 {
				t.Errorf("RequestDuration sample sum = %f, want > 0", gotSum)
			}
		})
	}
}

func TestRequestDuration_InferenceBuckets(t *testing.T) {
	RequestDuration.Reset()

	// Record a 30s observation and verify it lands in the correct bucket.
	RecordRequest("sdxl", "txt2img", "POST", 200, 30*time.Second)

	observer, err := RequestDuration.GetMetricWithLabelValues("sdxl", "txt2img")
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues: %v", err)
	}

	var m dto.Metric
	if err := observer.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("Write metric: %v", err)
	}

	// Verify custom bucket boundaries are present (not default sub-second buckets).
	buckets := m.GetHistogram().GetBucket()
	wantBounds := []float64{1, 2.5, 5, 10, 15, 30, 60, 120, 300}
	if len(buckets) != len(wantBounds) {
		t.Fatalf("bucket count = %d, want %d", len(buckets), len(wantBounds))
	}
	for i, b := range buckets {
		if b.GetUpperBound() != wantBounds[i] {
			t.Errorf("bucket[%d] = %f, want %f", i, b.GetUpperBound(), wantBounds[i])
		}
	}

	// 30s observation should be counted in the le=30 bucket.
	for _, b := range buckets {
		if b.GetUpperBound() == 30 {
			if b.GetCumulativeCount() != 1 {
				t.Errorf("le=30 bucket count = %d, want 1", b.GetCumulativeCount())
			}
			break
		}
	}
}

func TestUpdatePodMetrics(t *testing.T) {
	PoolQueueDepth.Reset()
	PoolPodsTotal.Reset()

	pods := []PodSnapshot{
		{IP: "10.0.0.1", QueueSize: 3, Healthy: true},
		{IP: "10.0.0.2", QueueSize: 0, Healthy: true},
		{IP: "10.0.0.3", QueueSize: 1, Healthy: false},
	}
	UpdatePodMetrics("sdxl", pods)

	// Check queue depths.
	if got := testutil.ToFloat64(PoolQueueDepth.WithLabelValues("sdxl", "10.0.0.1")); got != 3 {
		t.Errorf("QueueDepth(10.0.0.1) = %f, want 3", got)
	}
	if got := testutil.ToFloat64(PoolQueueDepth.WithLabelValues("sdxl", "10.0.0.2")); got != 0 {
		t.Errorf("QueueDepth(10.0.0.2) = %f, want 0", got)
	}
	if got := testutil.ToFloat64(PoolQueueDepth.WithLabelValues("sdxl", "10.0.0.3")); got != 1 {
		t.Errorf("QueueDepth(10.0.0.3) = %f, want 1", got)
	}

	// Check pod counts by state.
	if got := testutil.ToFloat64(PoolPodsTotal.WithLabelValues("sdxl", "healthy")); got != 2 {
		t.Errorf("PodsTotal(healthy) = %f, want 2", got)
	}
	if got := testutil.ToFloat64(PoolPodsTotal.WithLabelValues("sdxl", "unhealthy")); got != 1 {
		t.Errorf("PodsTotal(unhealthy) = %f, want 1", got)
	}
}

func TestDeletePodMetrics(t *testing.T) {
	PoolQueueDepth.Reset()

	// Set up a pod metric, then delete it.
	PoolQueueDepth.WithLabelValues("sdxl", "10.0.0.1").Set(5)

	count := testutil.CollectAndCount(PoolQueueDepth)
	if count != 1 {
		t.Fatalf("QueueDepth series before delete = %d, want 1", count)
	}

	DeletePodMetrics("sdxl", "10.0.0.1")

	count = testutil.CollectAndCount(PoolQueueDepth)
	if count != 0 {
		t.Errorf("QueueDepth series after delete = %d, want 0", count)
	}
}

func TestBackendErrors(t *testing.T) {
	BackendErrors.Reset()

	RecordBackendError("sdxl", "prompt")
	RecordBackendError("sdxl", "prompt")
	RecordBackendError("sdxl", "history")
	RecordBackendError("flux", "queue_poll")

	counter, err := BackendErrors.GetMetricWithLabelValues("sdxl", "prompt")
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues: %v", err)
	}
	if got := testutil.ToFloat64(counter); got != 2 {
		t.Errorf("BackendErrors(sdxl, prompt) = %f, want 2", got)
	}

	counter, err = BackendErrors.GetMetricWithLabelValues("sdxl", "history")
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues: %v", err)
	}
	if got := testutil.ToFloat64(counter); got != 1 {
		t.Errorf("BackendErrors(sdxl, history) = %f, want 1", got)
	}

	counter, err = BackendErrors.GetMetricWithLabelValues("flux", "queue_poll")
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues: %v", err)
	}
	if got := testutil.ToFloat64(counter); got != 1 {
		t.Errorf("BackendErrors(flux, queue_poll) = %f, want 1", got)
	}
}

func TestRecordRequest_EmptyWorkflowSkipsDuration(t *testing.T) {
	RequestsTotal.Reset()
	RequestDuration.Reset()

	RecordRequest("sdxl", "", "GET", 200, 50*time.Millisecond)

	// Counter should still be incremented.
	counter, err := RequestsTotal.GetMetricWithLabelValues("sdxl", "", "GET", "200")
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues: %v", err)
	}
	got := testutil.ToFloat64(counter)
	if got != 1 {
		t.Errorf("RequestsTotal = %f, want 1", got)
	}

	// Duration should NOT have been recorded (workflow is empty).
	count := testutil.CollectAndCount(RequestDuration)
	if count != 0 {
		t.Errorf("RequestDuration series count = %d, want 0 (empty workflow)", count)
	}
}
